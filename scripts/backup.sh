#!/usr/bin/env bash
# Takes a consistent online backup of the PostgreSQL database of a running compose deployment and
# writes it to a private host directory. The application keeps running: `pg_dump` reads one
# transaction snapshot, so the file is consistent as of one instant, and it is checked before it
# is published (see docs/operations/backup-restore.md).
#
#   bash scripts/backup.sh [HOST_DIR]      # default HOST_DIR=./backups
#
# Environment: COMPOSE (default "docker compose"; add `--env-file FILE` when the deployment uses
# one other than .env). The database is the one the application is configured for: the name is
# read from the rendered Compose configuration, so a `COMPANION_DB_NAME` set in .env or exported
# in the shell (as after a restore switch) is honoured and the superseded database is never dumped.
# The directory is created 0700 and the dump and its checksum 0600, because a dump holds user data
# and the encrypted grants. Copy it to a protected place off this host yourself; the grant
# encryption key is NOT in it and must be kept separately. Nothing here rotates or deletes backups.
set -euo pipefail
cd "$(dirname "$0")/.."

COMPOSE=${COMPOSE:-docker compose}
# The application URL is the one thing that names the active database. The rendered configuration
# holds secrets, so it is only filtered here, never printed.
DB=$($COMPOSE config 2>/dev/null | sed -n "s#^ *EVE_COMPANION__DATABASE__URL: *[\"']\{0,1\}postgres://[^/]*/\([A-Za-z0-9_]*\)[\"']\{0,1\}\$#\1#p" | head -1) || true
[[ "$DB" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] \
  || { echo "backup: cannot tell which database the application uses; does '$COMPOSE config' render (POSTGRES_PASSWORD set, right --env-file)?" >&2; exit 1; }
DEST_DIR=${1:-./backups}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
NAME="companion-$STAMP.dump"

umask 077
mkdir -p "$DEST_DIR"
chmod 700 "$DEST_DIR"
partial="$DEST_DIR/$NAME.partial"
# EXIT, not ERR: the refusals below use `exit 1`, which an ERR trap does not see. After the rename
# there is no partial file left and the removal is a no-op.
trap 'rm -f -- "$partial"' EXIT

# Custom format: compressed, selectable and restorable in parallel. No owner or ACL entries, so a
# restore does not depend on the role names of this server.
$COMPOSE exec -T postgres pg_dump -U eve_companion -d "$DB" --format=custom --no-owner --no-acl >"$partial"

# A dump that cannot be listed is not a backup. The table of contents must hold table data and
# the migration history. The exit status is deliberately not checked: `pg_restore --list` reads only
# the table of contents and exits, and podman then reports the unread rest of stdin as a failed
# attach (exit 1, "connection reset by peer") after a complete listing. A damaged or empty dump
# yields no listing, so the check below on the listing itself is what refuses it.
toc=$($COMPOSE exec -T postgres pg_restore --list <"$partial") || true
# A here-string, not a pipe: with pipefail, `grep -q` closing the pipe early would fail the check.
grep -q 'TABLE DATA public _sqlx_migrations' <<<"$toc" \
  || { echo "backup: the dump has no migration history; not publishing it" >&2; exit 1; }

# The listing reads only the table of contents. A damaged data section passes it, so read the
# whole archive too: `pg_restore` decompresses every table's data and fails on a damaged block.
# Unlike the listing it consumes all of stdin, so its exit status is reliable under podman.
$COMPOSE exec -T postgres pg_restore --file=- --no-owner --no-acl <"$partial" >/dev/null \
  || { echo "backup: the dump cannot be read back in full; not publishing it" >&2; exit 1; }

mv "$partial" "$DEST_DIR/$NAME"
(cd "$DEST_DIR" && sha256sum "$NAME" >"$NAME.sha256")
trap - EXIT
echo "backup: $DEST_DIR/$NAME ($(wc -c <"$DEST_DIR/$NAME") bytes, sha256 in $NAME.sha256)"
