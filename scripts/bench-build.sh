#!/usr/bin/env bash
# Build timing for the Go migration (G00.5, G04.3). Usage: BENCH_TARGET_DIR=<empty dir> bench-build.sh rust [reps]
# Prints "case,run,seconds". Uses a private target dir so other builds do not interfere.
# Cases: cold-check (empty target, downloads present), edit-check, edit-test, edit-build.
set -eu
cd "$(dirname "$0")/.."
mode=${1:?usage: bench-build.sh rust [reps]}; reps=${2:-5}
[ "$mode" = rust ] || { echo "only rust is implemented until G01" >&2; exit 2; }
export CARGO_TARGET_DIR=${BENCH_TARGET_DIR:?set BENCH_TARGET_DIR to an empty directory}
mkdir -p "$CARGO_TARGET_DIR"
[ -z "$(ls -A "$CARGO_TARGET_DIR")" ] || { echo "BENCH_TARGET_DIR must be empty" >&2; exit 1; }
file=${BENCH_EDIT_FILE:-modules/market-alerts/src/domain.rs}
test_filter=${BENCH_TEST_FILTER:-domain::}
cp "$file" "$CARGO_TARGET_DIR/edit.bak"
trap 'cp "$CARGO_TARGET_DIR/edit.bak" "$file"' EXIT
t() { local s e; s=$(date +%s.%N); "$@" >/dev/null 2>&1; e=$(date +%s.%N); awk -v s="$s" -v e="$e" 'BEGIN{printf "%.2f", e-s}'; }
cargo fetch --locked >/dev/null 2>&1
echo "case,run,seconds"
echo "cold-check,1,$(t cargo check -p companion --locked)"
cargo test -p market-alerts --lib --locked --no-run >/dev/null 2>&1
passed=$(cargo test -p market-alerts --lib --locked "$test_filter" 2>&1 | sed -n 's/^test result: ok\. \([0-9]*\) passed.*/\1/p')
[ "${passed:-0}" -gt 0 ] || { echo "filter ran no tests" >&2; exit 1; }
echo "# focused test runs $passed tests" >&2
cargo build -p companion --locked >/dev/null 2>&1
for i in $(seq "$reps"); do
  echo "// bench $i" >> "$file"; echo "edit-check,$i,$(t cargo check -p companion --locked)"
  echo "// bench $i b" >> "$file"; echo "edit-test,$i,$(t cargo test -p market-alerts --lib --locked "$test_filter")"
  echo "// bench $i c" >> "$file"; echo "edit-build,$i,$(t cargo build -p companion --locked)"
done
