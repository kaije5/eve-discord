#!/usr/bin/env bash
# Tests go-release-tag.sh: accepted and refused tags.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
fail=0
check() { # expected(0|1) tag
  "$here/go-release-tag.sh" "$2" >/dev/null 2>&1; got=$?
  if [[ $got -ne $1 ]]; then echo "FAIL $2: expected rc=$1, got rc=$got"; fail=1; else echo "PASS $2"; fi
}
check 0 go-v0.1.0
check 0 go-v0.2.0-rc.1
check 0 go-v1.12.3-rc.10
check 1 v0.1.0-rc.6
check 1 go-v0.1.0-rc.0
check 1 go-v0.1.0-rc.01
check 1 go-v0.1
check 1 go-v0.1.0-beta
check 1 go-v0.1.0-rc.1x
check 1 xgo-v0.1.0
check 1 ""
exit $fail
