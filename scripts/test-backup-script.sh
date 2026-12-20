#!/usr/bin/env bash
# Offline test of scripts/backup.sh against a fake `compose`. No containers needed.
#
# The fake reproduces what podman does when `pg_restore --list` reads only the table of contents
# and exits before consuming its stdin: the full listing is written, but the command exits 1
# ("write unixpacket ... attach: connection reset by peer"). backup.sh must not treat that as a
# damaged dump, and must still refuse a dump whose listing is empty or has no migration history.
#
#   bash scripts/test-backup-script.sh
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

cat >"$WORK/fake-compose" <<'FAKE'
#!/usr/bin/env bash
# FAKE_LIST: ok | closed-stdin | empty | no-migrations   (the table-of-contents listing)
# FAKE_DATA: ok | corrupt                                  (reading the whole archive)
case "$1" in
  config)
    echo "    EVE_COMPANION__DATABASE__URL: postgres://eve_companion:secret@postgres:5432/eve_companion"
    ;;
  exec)
    shift
    case "$*" in
      *pg_dump*) printf 'PGDMP-fake-dump' ;;
      *"pg_restore --file"*)
        # A full read consumes all of stdin, like the real command.
        cat >/dev/null
        case "${FAKE_DATA:-ok}" in
          ok)      echo "-- sql"; exit 0 ;;
          corrupt) echo "pg_restore: error: could not uncompress data: incorrect data check" >&2; exit 1 ;;
        esac ;;
      *"pg_restore --list"*)
        case "${FAKE_LIST:-ok}" in
          ok)            echo "1; 0 0 TABLE DATA public _sqlx_migrations x"; exit 0 ;;
          closed-stdin)  echo "1; 0 0 TABLE DATA public _sqlx_migrations x"
                         echo "Error: write unixpacket @->/proc/self/fd/15/attach: write: connection reset by peer" >&2
                         exit 1 ;;
          empty)         exit 1 ;;
          no-migrations) echo "1; 0 0 TABLE DATA public users x"; exit 0 ;;
        esac ;;
    esac ;;
esac
FAKE
chmod +x "$WORK/fake-compose"

fail=0
pass()   { echo "ok    $*"; }
failed() { echo "FAIL  $*"; fail=1; }

# run_backup MODE DIR -> exit status of backup.sh
run_backup() { FAKE_LIST=$1 FAKE_DATA=${FAKE_DATA:-ok} COMPOSE="$WORK/fake-compose" bash scripts/backup.sh "$2" >"$WORK/out.log" 2>&1; }

if run_backup ok "$WORK/b-ok" && [ "$(ls "$WORK"/b-ok/*.dump | wc -l)" = 1 ]; then
  pass "publishes a dump when the listing is clean"
else failed "clean listing"; cat "$WORK/out.log"; fi

if run_backup closed-stdin "$WORK/b-closed" && [ "$(ls "$WORK"/b-closed/*.dump | wc -l)" = 1 ]; then
  pass "publishes a dump when pg_restore --list exits 1 after a full listing (podman closed stdin)"
else failed "podman closed-stdin listing was rejected"; cat "$WORK/out.log"; fi

for mode in empty no-migrations; do
  if run_backup "$mode" "$WORK/b-$mode"; then failed "accepted a dump with $mode listing"
  elif ls "$WORK"/b-$mode/*.dump >/dev/null 2>&1; then failed "published a dump with $mode listing"
  elif ls "$WORK"/b-$mode/*.partial >/dev/null 2>&1; then failed "left a partial file ($mode)"
  else pass "refuses a dump with $mode listing and leaves nothing behind"; fi
done

# A listing reads only the table of contents; a damaged data section needs the full archive read.
if FAKE_DATA=corrupt run_backup ok "$WORK/b-corrupt"; then failed "accepted a dump with a damaged data section"
elif ls "$WORK"/b-corrupt/*.dump >/dev/null 2>&1 || ls "$WORK"/b-corrupt/*.sha256 >/dev/null 2>&1; then
  failed "published a dump with a damaged data section"
elif ls "$WORK"/b-corrupt/*.partial >/dev/null 2>&1; then failed "left a partial file (corrupt data)"
else pass "refuses a dump whose data section is damaged and leaves nothing behind"; fi

if [ "$(stat -c %a "$WORK/b-ok")" = 700 ] && [ "$(stat -c %a "$(ls "$WORK"/b-ok/*.dump)")" = 600 ]; then
  pass "directory 0700 and dump 0600"
else failed "permissions"; fi

[ "$fail" = 0 ] && echo "backup script tests passed" || { echo "backup script tests FAILED"; exit 1; }
