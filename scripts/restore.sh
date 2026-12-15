#!/usr/bin/env bash
# Restores a database backup into a NEW, empty data volume. It never overwrites a volume and
# never touches the current one, so the old volume stays as the rollback.
#
#   bash scripts/restore.sh BACKUP_FILE NEW_VOLUME_NAME
#   DRILL=1 bash scripts/restore.sh BACKUP_FILE drill-volume   # restore, verify, time it, delete the volume
#
# Then switch over (see docs/operations/backup-restore.md):
#   COMPANION_DATA_VOLUME=NEW_VOLUME_NAME docker compose up -d
#
# The restore refuses when: the application container is running, the volume already exists,
# the backup fails its integrity, foreign key or migration checks, or it comes from a newer
# build. It runs the image's `companion db restore`, which also refuses stale WAL files.
set -euo pipefail
cd "$(dirname "$0")/.."

BACKUP=${1:?usage: restore.sh BACKUP_FILE NEW_VOLUME_NAME}
VOLUME=${2:?usage: restore.sh BACKUP_FILE NEW_VOLUME_NAME}
ENGINE=${ENGINE:-docker}
COMPOSE=${COMPOSE:-docker compose}
IMAGE=${COMPANION_IMAGE:-eve-companion:local}

[ -f "$BACKUP" ] || { echo "restore: $BACKUP is not a file" >&2; exit 1; }

if [ "${DRILL:-0}" != 1 ] && [ -n "$($COMPOSE ps --status running -q companion 2>/dev/null)" ]; then
  echo "restore: the application is running. Stop it first: $COMPOSE stop companion" >&2
  exit 1
fi
if $ENGINE volume inspect "$VOLUME" >/dev/null 2>&1; then
  echo "restore: volume $VOLUME already exists; choose a new name (the old volume is your rollback)" >&2
  exit 1
fi

start=$(date +%s)
$ENGINE volume create "$VOLUME" >/dev/null
cleanup_on_failure() { $ENGINE volume rm -f "$VOLUME" >/dev/null 2>&1 || true; }
trap cleanup_on_failure ERR

ABS=$(cd "$(dirname "$BACKUP")" && pwd)/$(basename "$BACKUP")
# Run as the application user so the restored file is owned by it.
$ENGINE run --rm --user 10001 --read-only \
  -v "$ABS:/in/backup.db:ro" -v "$VOLUME:/app/data" \
  --entrypoint companion "$IMAGE" db restore /in/backup.db /app/data/companion.db

elapsed=$(( $(date +%s) - start ))
echo "restore: ok into volume $VOLUME in ${elapsed}s"

if [ "${DRILL:-0}" = 1 ]; then
  $ENGINE volume rm -f "$VOLUME" >/dev/null
  echo "drill: volume $VOLUME removed"
else
  echo "next: COMPANION_DATA_VOLUME=$VOLUME $COMPOSE up -d"
fi
trap - ERR
