#!/usr/bin/env bash
# Takes a consistent online backup of the SQLite database of a running compose deployment and
# copies it to a host directory. The application keeps running; the backup is a single
# `VACUUM INTO` snapshot that includes everything committed to the WAL, verified before it is
# published (see docs/operations/backup-restore.md).
#
#   bash scripts/backup.sh [HOST_DIR]      # default HOST_DIR=./backups
#
# Environment: COMPOSE (default "docker compose"), COMPOSE_PROJECT_NAME / -p as usual,
# COMPANION_ENV_FILE (default .env). The result is mode 0600. Copy it off the host yourself.
set -euo pipefail
cd "$(dirname "$0")/.."

COMPOSE=${COMPOSE:-docker compose}
DEST_DIR=${1:-./backups}
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
NAME="companion-$STAMP.db"

umask 077
mkdir -p "$DEST_DIR"

# Inside the data volume first (atomic publish, verified), then streamed out.
$COMPOSE run --rm --no-deps -T --entrypoint sh companion -c \
  "mkdir -p /app/data/backups && companion db backup /app/data/companion.db /app/data/backups/$NAME"
$COMPOSE run --rm --no-deps -T --entrypoint cat companion "/app/data/backups/$NAME" >"$DEST_DIR/$NAME.partial"
mv "$DEST_DIR/$NAME.partial" "$DEST_DIR/$NAME"
echo "backup: $DEST_DIR/$NAME"

# Keep the last KEEP backups inside the volume (default 7); host copies are yours to rotate.
KEEP=${KEEP:-7}
$COMPOSE run --rm --no-deps -T --entrypoint sh companion -c \
  "ls -1t /app/data/backups/companion-*.db 2>/dev/null | tail -n +$((KEEP + 1)) | xargs -r rm -f --"
