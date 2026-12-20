#!/usr/bin/env bash
# Restores a database backup into a NEW, empty database on the compose PostgreSQL service. It never
# overwrites a database and never touches the live one, so the old database stays as the rollback.
#
#   bash scripts/restore.sh BACKUP_FILE NEW_DATABASE_NAME
#   DRILL=1 bash scripts/restore.sh BACKUP_FILE drill_db   # restore, verify, time it, remove the database
#
# Then switch over (see docs/operations/backup-restore.md): stop the application, set
# COMPANION_DB_NAME=NEW_DATABASE_NAME in .env, set a fresh EVE_COMPANION__REDIS__KEY_NAMESPACE, and
# recreate the stack.
#
# The restore refuses when: the PostgreSQL service is not running, the name is not a plain
# lowercase identifier, the database already exists, the checksum file beside the backup does not
# match, `pg_restore` reports any error, or the restored database fails the checks below
# (migration history present and clean, every identity sequence ahead of its rows, every foreign
# key validated, no history newer than this checkout knows, every migration checksum equal to the
# shipped file's). A failed restore removes its database.
set -euo pipefail
cd "$(dirname "$0")/.."

BACKUP=${1:?usage: restore.sh BACKUP_FILE NEW_DATABASE_NAME}
NEW=${2:?usage: restore.sh BACKUP_FILE NEW_DATABASE_NAME}
COMPOSE=${COMPOSE:-docker compose}
ROLE=eve_companion

[ -f "$BACKUP" ] || { echo "restore: $BACKUP is not a file" >&2; exit 1; }
[[ "$NEW" =~ ^[a-z][a-z0-9_]{0,40}$ ]] \
  || { echo "restore: the database name must be lowercase letters, digits and underscores" >&2; exit 1; }
[ -n "$($COMPOSE ps --status running -q postgres 2>/dev/null)" ] \
  || { echo "restore: the postgres service is not running: $COMPOSE up -d postgres" >&2; exit 1; }

if [ -f "$BACKUP.sha256" ]; then
  (cd "$(dirname "$BACKUP")" && sha256sum --check --status "$(basename "$BACKUP").sha256") \
    || { echo "restore: $BACKUP does not match its checksum file" >&2; exit 1; }
fi

psql() { $COMPOSE exec -T postgres psql -U "$ROLE" -d postgres -v ON_ERROR_STOP=1 -X -q "$@"; }
exists=$(psql -tA -c "SELECT 1 FROM pg_database WHERE datname = '$NEW'")
[ -z "$exists" ] || { echo "restore: database $NEW already exists; choose a new name (the old database is your rollback)" >&2; exit 1; }

start=$(date +%s)
psql -c "CREATE DATABASE \"$NEW\""
remove_new() { psql -c "DROP DATABASE IF EXISTS \"$NEW\" WITH (FORCE)" >/dev/null 2>&1 || true; }
trap remove_new ERR

# Owner and privileges come from the target server, not from the backup.
$COMPOSE exec -T postgres pg_restore -U "$ROLE" -d "$NEW" --exit-on-error --no-owner --no-acl <"$BACKUP"

highest=$(ls migrations/postgres/*.sql | sed 's|.*/0*\([0-9][0-9]*\)_.*|\1|' | sort -n | tail -1)
report=$($COMPOSE exec -T postgres psql -U "$ROLE" -d "$NEW" -v ON_ERROR_STOP=1 -X -q -tA <<'SQL'
DO $$
DECLARE
  r record;
  max_id bigint;
  last_id bigint;
BEGIN
  IF (SELECT count(*) FROM _sqlx_migrations) = 0 THEN
    RAISE EXCEPTION 'the backup has no migration history';
  END IF;
  IF EXISTS (SELECT 1 FROM _sqlx_migrations WHERE NOT success) THEN
    RAISE EXCEPTION 'the migration history records a failed migration';
  END IF;
  FOR r IN SELECT table_schema AS s, table_name AS t, column_name AS c
           FROM information_schema.columns
           WHERE is_identity = 'YES' AND table_schema = 'public' LOOP
    EXECUTE format('SELECT coalesce(max(%I), 0) FROM %I.%I', r.c, r.s, r.t) INTO max_id;
    last_id := pg_sequence_last_value(pg_get_serial_sequence(format('%I.%I', r.s, r.t), r.c)::regclass);
    IF coalesce(last_id, 0) < max_id THEN
      RAISE EXCEPTION 'the sequence of %.% (%) is behind its rows (%)', r.t, r.c, coalesce(last_id, 0), max_id;
    END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE contype = 'f' AND NOT convalidated) THEN
    RAISE EXCEPTION 'a foreign key is not validated';
  END IF;
END $$;
SELECT 'migrations=' || count(*) || ' newest=' || max(version) FROM _sqlx_migrations;
SELECT 'tables=' || count(*) FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE';
SELECT 'identity_columns=' || count(*) FROM information_schema.columns WHERE table_schema = 'public' AND is_identity = 'YES';
SQL
)
echo "$report" | sed 's/^/restore: /'
newest=$(echo "$report" | sed -n 's/^migrations=[0-9]* newest=\([0-9]*\)$/\1/p')
if [ -n "$newest" ] && [ "$newest" -gt "$highest" ]; then
  echo "restore: the backup comes from a newer build (migration $newest, this checkout knows $highest)" >&2
  false
fi

# The application applies migrations at startup and refuses a history whose checksum differs from
# the shipped file (the stored value is the SHA-384 of the migration file). A restore that passed
# without this comparison would then fail to start, so compare every restored version here.
declare -A shipped
for f in migrations/postgres/*.sql; do
  base=$(basename "$f")
  shipped[$((10#${base%%_*}))]=$(sha384sum "$f" | cut -d' ' -f1)
done
restored=$($COMPOSE exec -T postgres psql -U "$ROLE" -d "$NEW" -v ON_ERROR_STOP=1 -X -q -tA \
  -c "SELECT version || ' ' || encode(checksum, 'hex') FROM _sqlx_migrations ORDER BY version")
while read -r version checksum; do
  [ -n "$version" ] || continue
  if [ -z "${shipped[$version]:-}" ]; then
    echo "restore: the backup has migration $version, which this checkout does not ship" >&2
    false
  elif [ "${shipped[$version]}" != "$checksum" ]; then
    echo "restore: migration $version in the backup has a different checksum than the shipped file; the application would refuse it at startup" >&2
    false
  fi
done <<<"$restored"
echo "restore: migration checksums match this checkout"

elapsed=$(( $(date +%s) - start ))
echo "restore: ok into database $NEW in ${elapsed}s"
trap - ERR
if [ "${DRILL:-0}" = 1 ]; then
  remove_new
  echo "drill: database $NEW removed"
else
  echo "Before starting, set EVE_COMPANION__REDIS__KEY_NAMESPACE to a new, unused value in the companion env file."
  echo "Then set COMPANION_DB_NAME=$NEW and recreate the stack (see docs/operations/backup-restore.md)."
fi
