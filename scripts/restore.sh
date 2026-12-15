#!/usr/bin/env bash
# Restores a database backup into a NEW, empty data volume. It never overwrites a volume and
# never touches the current one, so the old volume stays as the rollback.
#
#   bash scripts/restore.sh BACKUP_FILE NEW_VOLUME_NAME
#   DRILL=1 bash scripts/restore.sh BACKUP_FILE drill-volume   # restore, verify, time it, delete the volume
#
# Then switch over (see docs/operations/backup-restore.md):
#   Set a fresh EVE_COMPANION__REDIS__KEY_NAMESPACE in the app env file before starting.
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

# The operator owns the 0600 backup. Stream it into the new volume as the app
# user so the host file never needs broader permissions or a matching UID.
$ENGINE run --rm -i --user 10001 --read-only \
  -v "$VOLUME:/app/data" --entrypoint sh "$IMAGE" -ec '
    umask 077
    input=$(mktemp /app/data/.restore.XXXXXXXX)
    trap "rm -f -- $input" EXIT
    cat > "$input"
    companion db restore "$input" /app/data/companion.db
  ' < "$BACKUP"

elapsed=$(( $(date +%s) - start ))
echo "restore: ok into volume $VOLUME in ${elapsed}s"

if [ "${DRILL:-0}" = 1 ]; then
  $ENGINE volume rm -f "$VOLUME" >/dev/null
  echo "drill: volume $VOLUME removed"
else
  echo "Before starting, set EVE_COMPANION__REDIS__KEY_NAMESPACE to a new, unused value in the companion env file."
  echo "Then set COMPANION_DATA_VOLUME=$VOLUME and recreate companion (see docs/operations/backup-restore.md)."
fi
trap - ERR
