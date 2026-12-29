#!/usr/bin/env bash
# Build and test timing for the Go migration (G00.5, G04.3).
#
#   BENCH_DIR=<empty or new dir on a disk filesystem> bench-build.sh go|rust [reps]
#   bench-build.sh summary <csv>
# rust-sep: only the two-worktree cases, each worktree with a target directory of its own (the Rust best case)        median and slowest of every case
#
# Prints "case,run,seconds" on stdout and notes on stderr. Everything it builds lives under BENCH_DIR
# (caches, worktrees, binaries), which is removed afterwards unless BENCH_KEEP=1; nothing is written
# to the repository, because every timed command runs in a detached worktree of HEAD. BENCH_DIR must
# be on a disk filesystem: a RAM-backed copy is refused, since the plan excludes it.
#
# Go cases (module in backend/):
#   cold-build, cold-vet      empty GOCACHE, module downloads present, no network (GOPROXY=off)
#   worktree-build/-vet       a fresh worktree, warm shared GOCACHE
#   worktree-build-trimpath   same, with -trimpath for a cache primed with -trimpath
#   edit-check, edit-api-check   build ./... after a comment edit / after a new exported name in kernel/market
#   edit-test-{compile,run,total}   focused tests of marketalerts/domain after a comment edit; compile is
#                              go test -c, run is the test binary alone, total is plain go test -count=1
#   edit-api-test-total       focused tests of marketalerts/application after a kernel/market API edit
#   edit-db-test-{compile,run}   a DB-backed focused test (needs TEST_POSTGRES_URL); run includes the
#                              per-test database creation, whose floor is the fastest test in the note
#   edit-build, edit-api-build   go build of cmd/companion after each kind of edit; the size is a note
#   full-{gofmt,vet,importcheck,compile,run}   verification after a leaf edit; compile is -run '^$',
#                              run is the full race run on the warm cache (needs both databases)
#   two-*                      two worktrees at once on one shared cache, and the same two one after the other
# Rust cases (workspace at the root) have the same shapes with cargo; see the script body.
# Every test case counts the tests it executed and fails when a filter ran none.
set -eu
cd "$(dirname "$0")/.."

if [ "${1:-}" = summary ]; then
  [ -f "${2:-}" ] || { echo "usage: bench-build.sh summary <csv>" >&2; exit 2; }
  grep -v '^case,' "$2" | grep -v '^#' | sort -t, -k1,1 -k3,3n | awk -F, '
    function flush(   m) { if (n) { m = (n % 2) ? v[(n-1)/2] : (v[n/2-1] + v[n/2]) / 2; printf "%s,%d,%.2f,%.2f\n", c, n, m, v[n-1] } }
    { if ($1 != c) { flush(); c = $1; n = 0 } v[n++] = $3 }
    END { flush() }' | { echo "case,runs,median,slowest"; cat; }
  exit 0
fi

mode=${1:?usage: bench-build.sh go|rust [reps]}; reps=${2:-5}
case "$mode" in go|rust|rust-sep) ;; *) echo "mode must be go, rust or rust-sep" >&2; exit 2;; esac
dir=${BENCH_DIR:?set BENCH_DIR to an empty or new directory on a disk filesystem}
mkdir -p "$dir"
[ -z "$(ls -A "$dir")" ] || { echo "BENCH_DIR must be empty" >&2; exit 1; }
fstype=$(stat -f -c %T "$dir")
case "$fstype" in tmpfs|ramfs) echo "BENCH_DIR is on $fstype; use a disk" >&2; exit 1;; esac
dir=$(cd "$dir" && pwd)
echo "# host: $(nproc) threads, load $(cut -d' ' -f1-3 /proc/loadavg), fs $fstype, commit $(git rev-parse --short HEAD)" >&2

cleanup() {
  # newtree runs in a subshell, so the list of worktrees is not kept: delete the directory, then let git
  # forget every worktree whose directory is gone (the other order leaves stale registrations behind)
  [ "${BENCH_KEEP:-0}" = 1 ] || { rm -rf "$dir"; git worktree prune >/dev/null 2>&1 || true; }
}
trap cleanup EXIT
newtree() { # name -> path of a new detached worktree of HEAD, untimed
  local p="$dir/wt-$1"; git worktree add -q --detach "$p" HEAD >/dev/null || { echo "git worktree add failed: $p" >&2; exit 1; }; echo "$p"
}
now() { date +%s.%N; }
secs() { awk -v s="$1" -v e="$2" 'BEGIN{printf "%.3f", e-s}'; }
# t <command...>: seconds of a successful command; a failing command fails the whole benchmark.
t() { local s e; s=$(now); "$@" >"$dir/last.out" 2>&1 || { echo "FAILED: $*" >&2; tail -20 "$dir/last.out" >&2; exit 1; }; e=$(now); secs "$s" "$e"; }
emit() { [ -n "$3" ] || { echo "no time recorded for $1 run $2" >&2; exit 1; }; echo "$1,$2,$3"; }
size_of() { du -sh "$1" | cut -f1; }
bytes_of() { stat -c %s "$1"; }
append() { printf '\n%s\n' "$2" >> "$1"; } # blank line first, as gofmt wants

# ---------------------------------------------------------------------------------------------- Go
if [ "$mode" = go ]; then
  export GOCACHE="$dir/gocache" GOFLAGS=-mod=readonly GOTOOLCHAIN=local
  mkdir -p "$GOCACHE"
  main=$(newtree main); gomain=$main/backend
  (cd "$gomain" && go mod download >/dev/null 2>&1) || true
  export GOPROXY=off # from here on nothing may touch the network: downloads are present
  leaf=internal/modules/marketalerts/domain/domain.go
  api=internal/kernel/market/market.go
  guard_pass() { # count executed tests in `go test -v` style output; fail when none ran
    local n; n=$(grep -c -e '^--- PASS' -e '^    --- PASS' "$1" || true)
    [ "$n" -gt 0 ] || { echo "filter ran no tests" >&2; tail -5 "$1" >&2; exit 1; }
    ! grep -q -e '--- SKIP' -e '^FAIL' "$1" || { echo "tests skipped or failed" >&2; exit 1; }
    echo "$n"
  }
  prime() { (cd "$1/backend" && go build ./... && go vet ./... && go test -c -o /dev/null ./internal/modules/marketalerts/domain && go test -c -o /dev/null ./internal/modules/marketalerts/application && go test -c -o /dev/null ./internal/modules/marketalerts/adapters/pgstore && go build -o "$dir/prime-bin" ./cmd/companion) >/dev/null 2>&1; }

  echo "case,run,seconds"
  # cold: empty cache per run, downloads present
  for i in $(seq "$reps"); do
    export GOCACHE="$dir/cold-$i"; mkdir -p "$GOCACHE"
    emit cold-build "$i" "$(cd "$gomain" && t go build ./...)"
    [ "$i" = 1 ] && echo "# cold go build ./... leaves a cache of $(size_of "$GOCACHE")" >&2
    rm -rf "$GOCACHE"; mkdir -p "$GOCACHE"
    emit cold-vet "$i" "$(cd "$gomain" && t go vet ./...)"
    rm -rf "$GOCACHE"
  done
  export GOCACHE="$dir/gocache"; mkdir -p "$GOCACHE"
  prime "$main"
  echo "# warm cache after priming: $(size_of "$GOCACHE")" >&2

  # fresh worktree, warm shared cache
  for i in $(seq "$reps"); do
    w=$(newtree "fresh$i")
    emit worktree-build "$i" "$(cd "$w/backend" && t go build ./...)"
    emit worktree-vet "$i" "$(cd "$w/backend" && t go vet ./...)"
    git worktree remove --force "$w" >/dev/null 2>&1 || true
  done
  # the same with -trimpath, which keeps the worktree directory out of the cache key
  export GOCACHE="$dir/gocache-trimpath"; mkdir -p "$GOCACHE"
  (cd "$gomain" && go build -trimpath ./... && go vet ./...) >/dev/null 2>&1
  for i in $(seq "$reps"); do
    w=$(newtree "tp$i")
    emit worktree-build-trimpath "$i" "$(cd "$w/backend" && t go build -trimpath ./...)"
    git worktree remove --force "$w" >/dev/null 2>&1 || true
  done
  export GOCACHE="$dir/gocache"

  # edits, focused tests, runnable binary: one primed worktree
  e=$(newtree edit); g=$e/backend; prime "$e"
  cd "$g"
  for i in $(seq "$reps"); do
    append "$leaf" "func benchProbe${i}a() int { return $i }"; emit edit-check "$i" "$(t go build ./...)"
    append "$api" "const BenchAPI$i = $i // bench"; emit edit-api-check "$i" "$(t go build ./...)"
    append "$leaf" "func benchProbe${i}b() int { return $i }"
    emit edit-test-compile "$i" "$(t go test -c -o "$dir/domain.test" ./internal/modules/marketalerts/domain)"
    s=$(now); "$dir/domain.test" -test.v -test.count=1 -test.run '^Test' >"$dir/run.out" 2>&1 || { tail "$dir/run.out" >&2; exit 1; }
    emit edit-test-run "$i" "$(secs "$s" "$(now)")"; n=$(guard_pass "$dir/run.out")
    append "$leaf" "func benchProbe${i}c() int { return $i }"
    emit edit-test-total "$i" "$(t go test -count=1 -v -run '^Test' ./internal/modules/marketalerts/domain)"; guard_pass "$dir/last.out" >/dev/null
    append "$api" "const BenchAPITest$i = $i // bench"
    emit edit-api-test-total "$i" "$(t go test -count=1 -v -run '^Test' ./internal/modules/marketalerts/application)"; m=$(guard_pass "$dir/last.out")
    append "$leaf" "func benchProbe${i}d() int { return $i }"
    emit edit-build "$i" "$(t go build -o "$dir/companion" ./cmd/companion)"
    append "$api" "const BenchAPIBuild$i = $i // bench"
    emit edit-api-build "$i" "$(t go build -o "$dir/companion" ./cmd/companion)"
    if [ -n "${TEST_POSTGRES_URL:-}" ]; then
      append "$leaf" "func benchProbe${i}e() int { return $i }"
      emit edit-db-test-compile "$i" "$(t go test -c -o "$dir/db.test" ./internal/modules/marketalerts/adapters/pgstore)"
      s=$(now); (cd internal/modules/marketalerts/adapters/pgstore && "$dir/db.test" -test.v -test.count=1 -test.run 'TestPercentage|TestChangeReports|TestClaim|TestACrossing' >"$dir/run.out" 2>&1) || { tail "$dir/run.out" >&2; exit 1; }
      emit edit-db-test-run "$i" "$(secs "$s" "$(now)")"; d=$(guard_pass "$dir/run.out")
      fastest=$(sed -n 's/^--- PASS: .* (\([0-9.]*\)s)$/\1/p' "$dir/run.out" | sort -n | head -1)
    fi
  done
  echo "# domain focused tests executed: $n; application focused tests executed: $m" >&2
  [ -z "${d:-}" ] || echo "# db tests executed: $d; the fastest takes ${fastest}s (database creation and migration dominate it)" >&2
  echo "# runnable binary: $(bytes_of "$dir/companion") bytes ($(size_of "$dir/companion")); cache after the edit cases: $(size_of "$GOCACHE")" >&2
  git -C "$e" checkout -- . >/dev/null 2>&1 || true

  # full verification after a leaf edit
  if [ -n "${TEST_POSTGRES_URL:-}" ] && [ -n "${TEST_REDIS_URL:-}" ]; then
    (cd "$g" && go test -race -count=1 -run '^$' ./... >/dev/null 2>&1) # the race-instrumented cache is primed untimed
    for i in $(seq "$reps"); do
      append "$leaf" "func benchProbe${i}full() int { return $i }"
      emit full-gofmt "$i" "$(t sh -c 'test -z "$(gofmt -l .)"')"
      emit full-vet "$i" "$(t go vet ./...)"
      emit full-importcheck "$i" "$(t go run ./cmd/importcheck .)"
      emit full-compile "$i" "$(t go test -race -count=1 -run '^$' ./...)"
      emit full-run "$i" "$(t go test -race -count=1 ./...)"
      ! grep -q -e '^FAIL' -e '^--- FAIL' "$dir/last.out" || { echo "full verification failed" >&2; exit 1; }
    done
    echo "# full run: $(grep -c '^ok' "$dir/last.out") packages ok ($(grep -c 'no test files' "$dir/last.out") without tests)" >&2
    git -C "$e" checkout -- . >/dev/null 2>&1 || true
  else
    echo "# full verification not run: TEST_POSTGRES_URL and TEST_REDIS_URL are required" >&2
  fi

  # two worktrees at once on one shared cache, and the same work one after the other
  a=$(newtree twoA); b=$(newtree twoB); prime "$a"; prime "$b"
  edit_pair() { local t=${1//-/_}; append "$a/backend/$leaf" "func benchProbeA$t() int { return 1 }"; append "$b/backend/$leaf" "func benchProbeB$t() int { return 1 }"; }
  par() { # par <name> <i> <command...>: the command in both worktrees at once; one row per worktree
    local name=$1 i=$2; shift 2; local s; s=$(now)
    (cd "$a/backend" && "$@" >"$dir/pa.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pa.t") &
    (cd "$b/backend" && "$@" >"$dir/pb.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pb.t") &
    wait
    emit "$name" "$i" "$(cat "$dir/pa.t")"; emit "$name" "$i" "$(cat "$dir/pb.t")"
  }
  for i in $(seq "$reps"); do
    edit_pair "$i"
    ta=$(cd "$a/backend" && t go test -count=1 -v -run '^Test' ./internal/modules/marketalerts/domain); guard_pass "$dir/last.out" >/dev/null
    tb=$(cd "$b/backend" && t go test -count=1 -v -run '^Test' ./internal/modules/marketalerts/domain); guard_pass "$dir/last.out" >/dev/null
    emit two-seq-test "$i" "$ta"; emit two-seq-test "$i" "$tb"
    edit_pair "$i-p"
    par two-par-test "$i" go test -count=1 -v -run '^Test' ./internal/modules/marketalerts/domain
    guard_pass "$dir/pa.out" >/dev/null; guard_pass "$dir/pb.out" >/dev/null
    edit_pair "$i-b"
    ta=$(cd "$a/backend" && t go build -o "$dir/a.bin" ./cmd/companion); tb=$(cd "$b/backend" && t go build -o "$dir/b.bin" ./cmd/companion)
    emit two-seq-build "$i" "$ta"; emit two-seq-build "$i" "$tb"
    edit_pair "$i-q"
    par two-par-build "$i" go build -o "$dir/p.bin" ./cmd/companion
  done
  # two brand-new worktrees building at the same time
  for i in $(seq "$reps"); do
    a=$(newtree "n${i}a"); b=$(newtree "n${i}b")
    par two-par-fresh-build "$i" go build ./...
    git worktree remove --force "$a" >/dev/null 2>&1 || true; git worktree remove --force "$b" >/dev/null 2>&1 || true
  done
  exit 0
fi

# -------------------------------------------------------------------------------------------- Rust
export CARGO_TARGET_DIR="$dir/target"
mkdir -p "$CARGO_TARGET_DIR"
leaf=modules/market-alerts/src/domain.rs
api=crates/kernel/src/market.rs
filter=${BENCH_TEST_FILTER:-domain::}
guard_rust() { # the number of tests a cargo test run executed; fail when none ran
  local n; n=$(sed -n 's/^test result: ok\. \([0-9]*\) passed.*/\1/p' "$1" | head -1)
  [ "${n:-0}" -gt 0 ] || { echo "filter ran no tests" >&2; tail -5 "$1" >&2; exit 1; }
  echo "$n"
}
if [ "$mode" = rust-sep ]; then
  a=$(newtree sepA); b=$(newtree sepB)
  (cd "$a" && cargo fetch --locked >/dev/null 2>&1) || true
  export CARGO_NET_OFFLINE=true
  inw() { local w=$1 d=$2; shift 2; (cd "$w" && CARGO_TARGET_DIR="$d" "$@"); } # command in a worktree with its own target dir
  for w in "$a:$dir/target-a" "$b:$dir/target-b"; do
    inw "${w%%:*}" "${w#*:}" sh -c 'cargo check -p companion --locked && cargo test -p market-alerts --lib --locked --no-run && cargo build -p companion --locked' >/dev/null 2>&1
  done
  echo "# two separate target dirs after priming: $(size_of "$dir/target-a") and $(size_of "$dir/target-b")" >&2
  echo "case,run,seconds"
  for i in $(seq "$reps"); do
    append "$a/$leaf" "#[allow(dead_code)] fn bench_probe_sa_${i}() -> u32 { $i }"; append "$b/$leaf" "#[allow(dead_code)] fn bench_probe_sb_${i}() -> u32 { $i }"
    ta=$(inw "$a" "$dir/target-a" t cargo test -p market-alerts --lib --locked "$filter"); guard_rust "$dir/last.out" >/dev/null
    tb=$(inw "$b" "$dir/target-b" t cargo test -p market-alerts --lib --locked "$filter"); guard_rust "$dir/last.out" >/dev/null
    emit two-sep-seq-test "$i" "$ta"; emit two-sep-seq-test "$i" "$tb"
    append "$a/$leaf" "#[allow(dead_code)] fn bench_probe_pa_${i}() -> u32 { $i }"; append "$b/$leaf" "#[allow(dead_code)] fn bench_probe_pb_${i}() -> u32 { $i }"
    s=$(now)
    (cd "$a" && CARGO_TARGET_DIR="$dir/target-a" cargo test -p market-alerts --lib --locked "$filter" >"$dir/pa.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pa.t") &
    (cd "$b" && CARGO_TARGET_DIR="$dir/target-b" cargo test -p market-alerts --lib --locked "$filter" >"$dir/pb.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pb.t") &
    wait
    guard_rust "$dir/pa.out" >/dev/null; guard_rust "$dir/pb.out" >/dev/null
    emit two-sep-par-test "$i" "$(cat "$dir/pa.t")"; emit two-sep-par-test "$i" "$(cat "$dir/pb.t")"
  done
  exit 0
fi
main=$(newtree main)
(cd "$main" && cargo fetch --locked >/dev/null 2>&1) || true
export CARGO_NET_OFFLINE=true # downloads are present; nothing may touch the network
echo "case,run,seconds"
for i in $(seq "$reps"); do
  rm -rf "$CARGO_TARGET_DIR"; mkdir -p "$CARGO_TARGET_DIR"
  emit cold-check "$i" "$(cd "$main" && t cargo check -p companion --locked)"
  [ "$i" = 1 ] && echo "# cold cargo check leaves a target dir of $(size_of "$CARGO_TARGET_DIR")" >&2
done
(cd "$main" && cargo test -p market-alerts --lib --locked --no-run && cargo build -p companion --locked) >/dev/null 2>&1
echo "# target dir after priming: $(size_of "$CARGO_TARGET_DIR")" >&2

for i in $(seq "$reps"); do
  w=$(newtree "fresh$i")
  emit worktree-check "$i" "$(cd "$w" && t cargo check -p companion --locked)"
  git worktree remove --force "$w" >/dev/null 2>&1 || true
done

e=$(newtree edit); cd "$e"
cargo check -p companion --locked >/dev/null 2>&1; cargo test -p market-alerts --lib --locked --no-run >/dev/null 2>&1; cargo build -p companion --locked >/dev/null 2>&1
for i in $(seq "$reps"); do
  append "$leaf" "#[allow(dead_code)] fn bench_probe_${i}_a() -> u32 { $i }"; emit edit-check "$i" "$(t cargo check -p companion --locked)"
  append "$api" "pub const BENCH_API_$i: u32 = $i; // bench"; emit edit-api-check "$i" "$(t cargo check -p companion --locked)"
  append "$leaf" "#[allow(dead_code)] fn bench_probe_${i}_b() -> u32 { $i }"; emit edit-test-total "$i" "$(t cargo test -p market-alerts --lib --locked "$filter")"; n=$(guard_rust "$dir/last.out")
  append "$api" "pub const BENCH_API_T$i: u32 = $i; // bench"; emit edit-api-test-total "$i" "$(t cargo test -p market-alerts --lib --locked "$filter")"; guard_rust "$dir/last.out" >/dev/null
  append "$leaf" "#[allow(dead_code)] fn bench_probe_${i}_c() -> u32 { $i }"; emit edit-build "$i" "$(t cargo build -p companion --locked)"
  append "$api" "pub const BENCH_API_B$i: u32 = $i; // bench"; emit edit-api-build "$i" "$(t cargo build -p companion --locked)"
done
echo "# focused tests executed: $n; debug binary: $(bytes_of "$CARGO_TARGET_DIR/debug/companion") bytes; target dir $(size_of "$CARGO_TARGET_DIR")" >&2
git -C "$e" checkout -- . >/dev/null 2>&1 || true

a=$(newtree twoA); b=$(newtree twoB)
for w in "$a" "$b"; do (cd "$w" && cargo check -p companion --locked && cargo test -p market-alerts --lib --locked --no-run && cargo build -p companion --locked) >/dev/null 2>&1; done
edit_pair() { local t=${1//-/_}; append "$a/$leaf" "#[allow(dead_code)] fn bench_probe_a_$t() -> u32 { 1 }"; append "$b/$leaf" "#[allow(dead_code)] fn bench_probe_b_$t() -> u32 { 1 }"; }
for i in $(seq "$reps"); do
  edit_pair "$i"
  ta=$(cd "$a" && t cargo test -p market-alerts --lib --locked "$filter"); guard_rust "$dir/last.out" >/dev/null
  tb=$(cd "$b" && t cargo test -p market-alerts --lib --locked "$filter"); guard_rust "$dir/last.out" >/dev/null
  emit two-seq-test "$i" "$ta"; emit two-seq-test "$i" "$tb"
  edit_pair "$i-p"
  s=$(now); (cd "$a" && cargo test -p market-alerts --lib --locked "$filter" >"$dir/pa.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pa.t") &
  (cd "$b" && cargo test -p market-alerts --lib --locked "$filter" >"$dir/pb.out" 2>&1; echo "$(secs "$s" "$(now)")" >"$dir/pb.t") &
  wait
  guard_rust "$dir/pa.out" >/dev/null; guard_rust "$dir/pb.out" >/dev/null
  emit two-par-test "$i" "$(cat "$dir/pa.t")"; emit two-par-test "$i" "$(cat "$dir/pb.t")"
done
