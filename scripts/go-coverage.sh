#!/usr/bin/env bash
# Go migration coverage table (G00.4). Modes:
#   list   print Rust test IDs (path::fn), sorted
#   init   write contracts/coverage.csv with every ID as "unported" (refuses to overwrite)
#   check  fail when a Rust test has no row, or a row has no test and is not status "removed".
#          Once the Rust sources are retired (no apps/, crates/ or modules/ directory) the test list
#          comes from contracts/frozen/rust-tests.txt, the list frozen while the sources existed.
#   freeze rewrite contracts/frozen/rust-tests.txt from the Rust sources (needs them)
#   retire fail while any row is "unported", "blocked", "failed" or "live-pending": the gate for
#          deleting the Rust tests (G08). Prints the count per Rust file.
set -eu
# Byte order everywhere: the frozen list, the table and `comm` must sort the same on every machine.
export LC_ALL=C
cd "$(dirname "$0")/.."
table=contracts/coverage.csv
frozen=contracts/frozen/rust-tests.txt
have_rust() { [ -d apps/companion ] || [ -d crates ] || [ -d modules ]; }
statuses="unported passed approved-reset blocked failed live-pending removed"

list() {
  if ! have_rust; then grep -v '^#' "$frozen"; return; fi
  find apps crates modules -name '*.rs' -not -path '*/target/*' -print0 | sort -z | xargs -0 awk '
    FILENAME != last { last = FILENAME; pending = 0; prop = 0 }
    /proptest!/ { prop = 1 }
    /^[[:space:]]*#\[(test|tokio::test|sqlx::test|rstest)/ { pending = 1; next }
    pending && /^[[:space:]]*(pub )?(async )?fn [A-Za-z0-9_]+/ {
      n = $0; sub(/.*fn /, "", n); sub(/[^A-Za-z0-9_].*/, "", n)
      print FILENAME "::" n; pending = 0; next }
    prop && /^[[:space:]]*fn [A-Za-z0-9_]+\(.* in / {
      n = $0; sub(/.*fn /, "", n); sub(/[^A-Za-z0-9_].*/, "", n)
      print FILENAME "::" n }
  ' | sort -u
}

owner() { # path -> module owner
  case "$1" in
    modules/*) echo "$1" | cut -d/ -f2 ;;
    crates/*) echo "platform:$(echo "$1" | cut -d/ -f2)" ;;
    apps/*) echo "app:$(echo "$1" | cut -d/ -f2)" ;;
  esac
}

case "${1:-}" in
  list) list ;;
  init)
    [ -e "$table" ] && { echo "refusing to overwrite $table" >&2; exit 1; }
    { echo "id,owner,fixture,expected,go_test,status,evidence,rationale"
      list | while IFS= read -r id; do echo "$id,$(owner "${id%%::*}"),,,,unported,,"; done
    } > "$table" ;;
  freeze)
    have_rust || { echo "no Rust sources to freeze" >&2; exit 1; }
    { echo "# Rust test ids (path::fn) at the L02 reference, frozen at G08. scripts/go-coverage.sh check reads this once the sources are retired."
      list; } > "$frozen" ;;
  retire)
    awk -F, 'NR>1 && ($6=="unported"||$6=="blocked"||$6=="failed"||$6=="live-pending"){split($1,a,"::"); n[a[1]]++; t++}
      END{for(k in n) printf "%5d %s\n", n[k], k | "sort -k2"; close("sort -k2"); printf "%5d TOTAL not dispositioned\n", t; exit (t>0)}' "$table" ;;
  check)
    fail=0
    if have_rust && [ -f "$frozen" ] && ! diff -q <(grep -v '^#' "$frozen") <(list) >/dev/null; then
      echo "$frozen differs from the Rust sources: run scripts/go-coverage.sh freeze" >&2; fail=1
    fi
    cut -d, -f1 "$table" | tail -n +2 | sort -u > "${TMPDIR:-/tmp}/cov-rows.$$"
    list > "${TMPDIR:-/tmp}/cov-tests.$$"
    while IFS= read -r id; do echo "unmapped Rust test: $id" >&2; fail=1
    done < <(comm -13 "${TMPDIR:-/tmp}/cov-rows.$$" "${TMPDIR:-/tmp}/cov-tests.$$")
    while IFS= read -r id; do
      grep -q "^$id,.*,removed," "$table" || { echo "row without test and not removed: $id" >&2; fail=1; }
    done < <(comm -23 "${TMPDIR:-/tmp}/cov-rows.$$" "${TMPDIR:-/tmp}/cov-tests.$$")
    while IFS=, read -r id _ _ _ _ st _ rat; do
      [ "$id" = id ] && continue
      case " $statuses " in *" $st "*) ;; *) echo "bad status '$st': $id" >&2; fail=1 ;; esac
      if [ "$st" = removed ] && [ -z "$rat" ]; then echo "removal needs rationale: $id" >&2; fail=1; fi
    done < "$table"
    rm -f "${TMPDIR:-/tmp}/cov-rows.$$" "${TMPDIR:-/tmp}/cov-tests.$$"
    [ $fail = 0 ] && echo "coverage ok: $(($(wc -l < "$table")-1)) rows" || exit 1 ;;
  *) echo "usage: $0 list|init|freeze|check|retire" >&2; exit 2 ;;
esac
