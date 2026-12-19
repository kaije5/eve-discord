#!/usr/bin/env bash
# Takes a consistent online backup of the PostgreSQL database of a running compose deployment and
# writes it to a private host directory. The application keeps running: `pg_dump` reads one
# transaction snapshot, so the file is consistent as of one instant, and it is checked before it
# is published (see docs/operations/backup-restore.md).
#
#   bash scripts/backup.sh [HOST_DIR]      # default HOST_DIR=./backups
#
# Environment: COMPOSE (default "docker compose"), COMPANION_DB_NAME (default eve_companion).
# The directory is created 0700 and the dump and its checksum 0600, because a dump holds user data
# and the encrypted grants. Copy it to a protected place off this host yourself; the grant
# encryption key is NOT in it and must be kept separately. Nothing here rotates or deletes backups.
set -euo pipefail
cd "$(dirname "$0")/.."

COMPOSE=${COMPOSE:-docker compose}
DB=${COMPANION_DB_NAME:-eve_companion}
DEST_DIR=${1:-./backups}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
NAME="companion-$STAMP.dump"

umask 077
mkdir -p "$DEST_DIR"
chmod 700 "$DEST_DIR"
partial="$DEST_DIR/$NAME.partial"
trap 'rm -f -- "$partial"' ERR

# Custom format: compressed, selectable and restorable in parallel. No owner or ACL entries, so a
# restore does not depend on the role names of this server.
$COMPOSE exec -T postgres pg_dump -U eve_companion -d "$DB" --format=custom --no-owner --no-acl >"$partial"

# A dump that cannot be listed is not a backup. The table of contents must hold table data and
# the migration history.
toc=$($COMPOSE exec -T postgres pg_restore --list <"$partial")
# A here-string, not a pipe: with pipefail, `grep -q` closing the pipe early would fail the check.
grep -q 'TABLE DATA public _sqlx_migrations' <<<"$toc" \
  || { echo "backup: the dump has no migration history; not publishing it" >&2; exit 1; }

mv "$partial" "$DEST_DIR/$NAME"
(cd "$DEST_DIR" && sha256sum "$NAME" >"$NAME.sha256")
trap - ERR
echo "backup: $DEST_DIR/$NAME ($(wc -c <"$DEST_DIR/$NAME") bytes, sha256 in $NAME.sha256)"
