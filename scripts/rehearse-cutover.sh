#!/usr/bin/env bash
# G06.6: rehearses the G07 switch twice, end to end, on SYNTHETIC data in disposable containers
# (docs/operations/backup-restore.md, docs/operations/release.md).
#
#   bash scripts/rehearse-cutover.sh
#
# Starts a throwaway PostgreSQL 17 and Redis 7 with unique names and random loopback ports, builds
# the Go `cutover` and `companion` binaries, loads scripts/rehearsal/seed-rust-era.sql into a
# database with the L02 schema (migrations 0001 to 0050) and then runs:
#   0  invalid migration checksum   (restore.sh and the cutover tool both refuse)
#   A  the ABORT run                (backup, restore, dry run, apply, start gate, abort, rollback)
#   B  the SUCCESSFUL run           (final backup, restore, dry run, apply, repeat, start Go, verify)
#   C  a failed carried purge       (stays owed, start succeeds, finished by the next start)
#   D  fresh Redis after the reset  (FLUSHALL, restart, recover from PostgreSQL)
#   E  a Go-era backup restored with no Rust on the PATH, then started
# and prints a timing for every phase. It uses the real scripts/backup.sh and scripts/restore.sh
# through scripts/rehearsal/compose-shim.sh. It never reads an env file, a deployment's database,
# the backups directory or any real credential, never talks to Discord or EVE (the ESI address is
# a closed loopback port, no Discord public key is set, and nothing is pending to send), and
# removes its containers on exit. Output goes to $REHEARSAL_OUT (default ~/.cache/eve-rehearsal/<time>).
#
# Settings: ENGINE (podman or docker, auto), PG_IMAGE, REDIS_IMAGE, REHEARSAL_OUT.
set -u
cd "$(dirname "$0")/.."
root=$PWD

ENGINE=${ENGINE:-$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)}
PG_IMAGE=${PG_IMAGE:-docker.io/library/postgres:17}
REDIS_IMAGE=${REDIS_IMAGE:-docker.io/library/redis:7}
stamp=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${REHEARSAL_OUT:-$HOME/.cache/eve-rehearsal/$stamp}
case "$OUT" in /tmp/*|/dev/shm/*) echo "refusing a RAM-backed output directory: $OUT" >&2; exit 2 ;; esac
mkdir -p "$OUT/bin" "$OUT/run" "$OUT/backups" "$OUT/reports"
chmod 700 "$OUT"
mkdir -p "$OUT/run/web" && echo "<title>rehearsal shell</title>" >"$OUT/run/web/index.html" # the web shell is a placeholder: grants need the web switched on

suffix="$$-$RANDOM"
pg_name="g066-rh-pg-$suffix"; redis_name="g066-rh-redis-$suffix"
free_port() { while :; do p=$((20000 + RANDOM % 30000)); (exec 3<>/dev/tcp/127.0.0.1/$p) 2>/dev/null || { echo "$p"; return; }; done; }
pg_port=$(free_port); redis_port=$(free_port); app_port=$(free_port)
pw=$(head -c 18 /dev/urandom | od -An -tx1 | tr -d ' \n')
legacy_ns="eve-rust-$suffix"
go_pid=
cleanup() {
  [ -n "$go_pid" ] && kill "$go_pid" 2>/dev/null
  $ENGINE rm -f "$pg_name" "$redis_name" >/dev/null 2>&1
}
trap cleanup EXIT

LOG=$OUT/rehearsal.log; TIMES=$OUT/timings.tsv; : >"$LOG"; printf 'phase\tms\texit\n' >"$TIMES"
say() { echo "$*" | tee -a "$LOG"; }
fails=0
check() { # check "what" status
  if [ "$2" = ok ]; then say "ok    $1"; else say "FAIL  $1"; fails=$((fails + 1)); fi
}
now_ms() { echo $(( $(date +%s%N) / 1000000 )); }
# phase NAME COMMAND...: runs the command, records its duration and exit status, keeps its output.
phase() {
  local name=$1; shift
  local s e rc
  s=$(now_ms); "$@" >"$OUT/reports/$name.out" 2>&1; rc=$?; e=$(now_ms)
  printf '%s\t%s\t%s\n' "$name" $((e - s)) "$rc" >>"$TIMES"
  say "phase $name: $((e - s)) ms, exit $rc"
  return $rc
}

pg() { $ENGINE exec -i "$pg_name" psql -U eve_companion -d "$1" -v ON_ERROR_STOP=1 -X -q -tA "${@:2}"; }
url() { echo "postgres://eve_companion:$pw@127.0.0.1:$pg_port/$1"; }
export REHEARSAL_PG=$pg_name REHEARSAL_ENGINE=$ENGINE
compose() { COMPOSE="bash $root/scripts/rehearsal/compose-shim.sh" REHEARSAL_DB=$1 "${@:2}"; }

say "== setup: $ENGINE, PostgreSQL and Redis containers (names and ports are random, nothing is read from the host)"
$ENGINE run -d --name "$pg_name" -e POSTGRES_USER=eve_companion -e POSTGRES_PASSWORD="$pw" -p "127.0.0.1:$pg_port:5432" \
  "$PG_IMAGE" -c max_connections=100 >/dev/null || exit 2
$ENGINE run -d --name "$redis_name" -p "127.0.0.1:$redis_port:6379" "$REDIS_IMAGE" >/dev/null || exit 2
for _ in $(seq 60); do $ENGINE exec "$pg_name" pg_isready -U eve_companion -d postgres >/dev/null 2>&1 && break; sleep 1; done
for _ in $(seq 30); do $ENGINE exec "$redis_name" redis-cli ping 2>/dev/null | grep -q PONG && break; sleep 1; done
redis() { $ENGINE exec "$redis_name" redis-cli "$@"; }

say "== build the binaries from this commit ($(git rev-parse --short HEAD))"
(cd backend && go build -trimpath -o "$OUT/bin/cutover" ./cmd/cutover && go build -trimpath -o "$OUT/bin/companion" ./cmd/companion) || exit 2
say "no Rust: $(command -v cargo >/dev/null && echo "cargo exists on this host but is never called") "

cutover() { # cutover DB NAMESPACE [flags...] -> runs the real tool; the URLs go in the environment only
  local db=$1 ns=$2; shift 2
  CUTOVER_DATABASE_URL=$(url "$db") CUTOVER_REDIS_URL="redis://127.0.0.1:$redis_port" "$OUT/bin/cutover" \
    -expect-database "$db" -legacy-namespace "$legacy_ns" -new-namespace "$ns" -migrations-dir migrations/postgres "$@"
}
# go_env DB NS [KEY=VALUE...]: the environment of a Go process on the rehearsal containers. Every
# value is a placeholder; the ESI address is a closed port and no Discord public key is set.
go_env() {
  local db=$1 ns=$2; shift 2
  exec env EVE_COMPANION__APP__ENVIRONMENT=test EVE_COMPANION__APP__BIND_ADDR="127.0.0.1:$app_port" \
    EVE_COMPANION__APP__PUBLIC_BASE_URL=http://localhost:8080 EVE_COMPANION__DISCORD__APPLICATION_ID=111 \
    EVE_COMPANION__DISCORD__BOT_TOKEN=rehearsal-placeholder EVE_COMPANION__EVE__CLIENT_ID=placeholder \
    EVE_COMPANION__EVE__CLIENT_SECRET=placeholder EVE_COMPANION__EVE__REDIRECT_URI=http://localhost:8080/auth/callback \
    EVE_COMPANION__EVE__ESI_BASE_URL=http://127.0.0.1:9 EVE_COMPANION__GRANTS__ENABLED=true EVE_COMPANION__INVENTORY__ENABLED=true \
    EVE_COMPANION__WEB__ENABLED=true EVE_COMPANION__WEB__ASSETS_DIR="$OUT/run/web" \
    EVE_COMPANION__DATABASE__URL="$(url "$db")" EVE_COMPANION__DATABASE__MIGRATIONS_DIR="$root/migrations/postgres" \
    EVE_COMPANION__REDIS__URL="redis://127.0.0.1:$redis_port" EVE_COMPANION__REDIS__KEY_NAMESPACE="$ns" \
    EVE_COMPANION__SECURITY__ENCRYPTION_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY= \
    EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS=2 "$@"
}
starts=0
start_go() { # start_go DB NS [KEY=VALUE...]: starts the companion in the background
  starts=$((starts + 1))
  (cd "$OUT/run" && go_env "$@" "$OUT/bin/companion") >"$OUT/reports/go-start-$starts-$1.log" 2>&1 &
  go_pid=$!
}
wait_ready() { for _ in $(seq 100); do [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$app_port/readyz")" = 200 ] && return 0; kill -0 "$go_pid" 2>/dev/null || return 1; sleep 0.1; done; return 1; }
stop_go() { [ -n "$go_pid" ] && { kill "$go_pid" 2>/dev/null; wait "$go_pid" 2>/dev/null; go_pid=; }; }
work_report() { (cd "$OUT/run" && go_env "$@" "$OUT/bin/companion" work-report); }

carried="grants_pending_purges accounts_pending_removals inventory_reservations logistics_pending_releases logistics_trips logistics_holds contracts_obligations contracts_reminders accounts_users accounts_characters market_alerts_alerts job_completion_guards"
stable="inventory_reservations logistics_pending_releases logistics_trips logistics_holds contracts_obligations contracts_reminders accounts_users accounts_characters market_alerts_alerts job_completion_guards"
carried_digest() { # carried_digest DB [TABLES]: a hash of the content of the tables a cutover carries forward untouched
  local t q=""
  for t in ${2:-$carried}; do q="$q SELECT '$t:' || coalesce(md5(string_agg(to_jsonb(x)::text, E'\n' ORDER BY to_jsonb(x)::text)), 'empty') FROM $t x UNION ALL"; done
  pg "$1" -c "${q% UNION ALL}" | sort | md5sum | cut -d' ' -f1
}
dump_digest() { $ENGINE exec "$pg_name" pg_dump -U eve_companion -d "$1" --format=plain --no-owner --no-acl | grep -v '^.\(un\)\{0,1\}restrict ' | sha256sum | cut -d' ' -f1; }
facts() { # the post-apply facts of a copy, one per line
  pg "$1" <<'SQL'
SELECT 'outbox_pending=' || count(*) FROM outbox WHERE status = 'pending';
SELECT 'running_attempts=' || count(*) FROM job_executions WHERE status = 'running';
SELECT 'notifications_sending=' || count(*) FROM market_alerts_notifications WHERE state = 'sending';
SELECT 'notifications_unsent=' || count(*) FROM market_alerts_notifications WHERE state = 'pending';
SELECT 'uncertain_quarantined=' || count(*) FROM market_alerts_notifications WHERE state = 'failed' AND last_error = 'unconfirmed by cutover';
SELECT 'grants_not_needs_reauth=' || count(*) FROM grants_grants WHERE status <> 'needs_reauth';
SELECT 'grant_schedules=' || count(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%';
SELECT 'pending_purges=' || count(*) FROM grants_pending_purges;
SELECT 'pending_removals=' || count(*) FROM accounts_pending_removals;
SELECT 'completion_guards=' || count(*) FROM job_completion_guards;
SELECT 'retired_outbox_archived=' || count(*) FROM cutover.retired_outbox;
SQL
}
want_after_apply="outbox_pending=0 running_attempts=0 notifications_sending=0 notifications_unsent=0 uncertain_quarantined=1 grants_not_needs_reauth=0 grant_schedules=0 pending_purges=1 pending_removals=1 completion_guards=2"
facts_ok() { local got; got=$(facts "$1" | tr '\n' ' '); for w in $want_after_apply; do case " $got" in *" $w "*) ;; *) say "      missing $w in: $got"; return 1 ;; esac; done; }

# --- the Rust-era source -----------------------------------------------------------------------
say "== seed: the synthetic Rust-era database (L02 schema, migrations 0001 to 0050, scripts/rehearsal/seed-rust-era.sql)"
pg postgres -c "CREATE DATABASE eve_rust_src" >/dev/null
# The shared history is applied by the Go migrator (it writes the same _sqlx_migrations table the
# Rust build reads); no Rust image is run. The rows are the synthetic seed.
(cd "$OUT/run" && go_env eve_rust_src "$legacy_ns" "$OUT/bin/companion" migrate) >"$OUT/reports/migrate-source.out" 2>&1
pg eve_rust_src <scripts/rehearsal/seed-rust-era.sql >/dev/null
migs=$(pg eve_rust_src -c "SELECT count(*) || ' newest=' || max(version) FROM _sqlx_migrations")
say "source database: $migs migrations"
redis SET "$legacy_ns:epoch" 1 >/dev/null; redis SET "$legacy_ns:canary" rust-era >/dev/null
src_dump_before=$(dump_digest eve_rust_src); src_carried=$(carried_digest eve_rust_src); src_stable=$(carried_digest eve_rust_src "$stable")

# --- 0. invalid migration checksum --------------------------------------------------------------
say "== 0: invalid migration checksum"
phase backup-0 compose eve_rust_src bash scripts/backup.sh "$OUT/backups"
good_dump=$(ls -t "$OUT/backups"/companion-*.dump | head -1)
phase restore-good bash -c "COMPOSE='bash $root/scripts/rehearsal/compose-shim.sh' REHEARSAL_DB=eve_rust_src bash scripts/restore.sh '$good_dump' eve_tamper_src"
pg eve_tamper_src -c "UPDATE _sqlx_migrations SET checksum = decode(repeat('00', 48), 'hex') WHERE version = 50" >/dev/null
sleep 1 # a second stamp for the second dump name
REHEARSAL_DB=eve_tamper_src compose eve_tamper_src bash scripts/backup.sh "$OUT/backups" >"$OUT/reports/backup-tampered.out" 2>&1
bad_dump=$(ls -t "$OUT/backups"/companion-*.dump | head -1)
COMPOSE="bash $root/scripts/rehearsal/compose-shim.sh" REHEARSAL_DB=eve_rust_src bash scripts/restore.sh "$bad_dump" eve_tamper_restore >"$OUT/reports/restore-tampered.out" 2>&1
rc=$?
[ $rc -ne 0 ] && grep -q "different checksum" "$OUT/reports/restore-tampered.out" && [ -z "$(pg postgres -c "SELECT 1 FROM pg_database WHERE datname = 'eve_tamper_restore'")" ] \
  && check "restore.sh refuses a backup with an altered migration checksum and leaves no database" ok || check "restore.sh refuses an altered checksum" bad
cutover eve_tamper_src "eve-go-$suffix-0" -json >"$OUT/reports/cutover-tampered.out" 2>&1; rc=$?
[ $rc -ne 0 ] && grep -qi "checksum\|migration" "$OUT/reports/cutover-tampered.out" && check "the cutover tool refuses the altered history (exit $rc, nothing written)" ok || check "the cutover tool refuses an altered checksum" bad
[ "$(pg eve_tamper_src -c "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'cutover'")" = 0 ] && check "the refused run created no ledger" ok || check "the refused run created no ledger" bad
pg postgres -c "DROP DATABASE eve_tamper_src WITH (FORCE)" >/dev/null

# --- A. the abort run ---------------------------------------------------------------------------
say "== A: abort and roll back"
ns_a="eve-go-$suffix-a"
t_a0=$(now_ms)
phase backup-a compose eve_rust_src bash scripts/backup.sh "$OUT/backups"
dump_a=$(ls -t "$OUT/backups"/companion-*.dump | head -1)
phase restore-a bash -c "COMPOSE='bash $root/scripts/rehearsal/compose-shim.sh' REHEARSAL_DB=eve_rust_src bash scripts/restore.sh '$dump_a' eve_cutover_a"
phase dryrun-a-unaccepted cutover eve_cutover_a "$ns_a"
[ $? -eq 1 ] && grep -qi "uncertain" "$OUT/reports/dryrun-a-unaccepted.out" && check "the dry run blocks on the uncertain send until it is accepted (exit 1)" ok || check "dry run blocks on the uncertain send" bad
cutover eve_cutover_a "$ns_a" -apply -confirm-database eve_cutover_a >"$OUT/reports/apply-a-unaccepted.out" 2>&1
[ $? -eq 1 ] && [ "$(pg eve_cutover_a -c "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'cutover'")" = 0 ] && check "an apply without -accept-uncertain refuses and writes nothing" ok || check "apply without -accept-uncertain refuses" bad
phase dryrun-a cutover eve_cutover_a "$ns_a" -accept-uncertain && check "dry run with the uncertain send accepted (exit 0)" ok || check "dry run accepted" bad
phase apply-a cutover eve_cutover_a "$ns_a" -accept-uncertain -apply -confirm-database eve_cutover_a && check "apply" ok || check "apply" bad
facts_ok eve_cutover_a && check "the copy has the expected post-apply facts" ok || check "post-apply facts of copy A" bad
# The abort trigger: Go is started with a namespace the marker does not name (an abort criterion).
start_go eve_cutover_a "eve-go-$suffix-wrong" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
wait_ready; rc=$?; sleep 0.2; stop_go
grep -q "namespace" "$OUT"/reports/go-start-*-eve_cutover_a.log && [ $rc -ne 0 ] && check "Go refuses a namespace the marker does not name (the abort trigger)" ok || check "Go refuses the wrong namespace" bad
say "ABORT decided: Go has not accepted a write or sent anything; rolling back"
t_rb0=$(now_ms)
rollback_a() {
  pg postgres -c "DROP DATABASE eve_cutover_a WITH (FORCE)" >/dev/null || { echo "could not drop the copy"; return 1; }
  redis --scan --pattern "$ns_a:*" | while read -r k; do redis DEL "$k" >/dev/null; done
  # the original is still the original: byte-identical dump, same carried tables, legacy Redis untouched
  [ "$(dump_digest eve_rust_src)" = "$src_dump_before" ] || { echo "the original database changed"; return 1; }
  [ "$(carried_digest eve_rust_src)" = "$src_carried" ] || { echo "carried tables of the original changed"; return 1; }
  [ "$(redis GET "$legacy_ns:canary" | tr -d '\r')" = rust-era ] || { echo "the legacy Redis namespace changed"; return 1; }
  # and the backup taken before the window still restores (the fallback of docs/operations/backup-restore.md)
  COMPOSE="bash $root/scripts/rehearsal/compose-shim.sh" REHEARSAL_DB=eve_rust_src DRILL=1 bash scripts/restore.sh "$dump_a" eve_rollback_drill
}
phase rollback-a rollback_a && check "rollback: the original database is byte-identical, legacy Redis untouched, the backup restores" ok || check "rollback of run A" bad
t_a1=$(now_ms); say "run A total: $((t_a1 - t_a0)) ms"

# --- B. the successful run ----------------------------------------------------------------------
say "== B: the successful switch"
ns_b="eve-go-$suffix-b"
t_b0=$(now_ms) # Rust is stopped: from here to /readyz is the downtime on the synthetic copy
phase backup-b compose eve_rust_src bash scripts/backup.sh "$OUT/backups"
dump_b=$(ls -t "$OUT/backups"/companion-*.dump | head -1)
phase restore-b bash -c "COMPOSE='bash $root/scripts/rehearsal/compose-shim.sh' REHEARSAL_DB=eve_rust_src bash scripts/restore.sh '$dump_b' eve_cutover_b"
phase dryrun-b cutover eve_cutover_b "$ns_b" -accept-uncertain -json && cp "$OUT/reports/dryrun-b.out" "$OUT/reports/dryrun-b.json" && check "dry run (exit 0)" ok || check "dry run of run B" bad
phase apply-b cutover eve_cutover_b "$ns_b" -accept-uncertain -apply -confirm-database eve_cutover_b -json && check "apply" ok || check "apply of run B" bad
facts_ok eve_cutover_b && check "post-apply facts" ok || check "post-apply facts of copy B" bad
[ "$(carried_digest eve_cutover_b)" = "$src_carried" ] && check "business records and durable obligations are byte-identical to the source" ok || check "carried tables identical" bad
phase repeat-b cutover eve_cutover_b "$ns_b" -accept-uncertain -apply -confirm-database eve_cutover_b && check "a repeat of the apply changes nothing (exit 0)" ok || check "repeat apply" bad
start_go eve_cutover_b "$ns_b" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
phase go-ready wait_ready && check "Go is ready with the start gate on" ok || check "Go ready" bad
t_b1=$(now_ms)
say "downtime on the synthetic copy (Rust stopped to Go ready): $((t_b1 - t_b0)) ms"
phase work-report work_report eve_cutover_b "$ns_b" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
cp "$OUT/reports/work-report.out" "$OUT/reports/work-report-b.json"
[ "$(pg eve_cutover_b -c "SELECT count(*) FROM outbox WHERE status = 'pending' AND idempotency_key LIKE 'k-%'")" = 0 ] && check "no legacy outbox row can publish; nothing is running" ok || check "legacy publication" bad
phase healthcheck bash -c "cd '$OUT/run' && EVE_COMPANION__APP__BIND_ADDR=127.0.0.1:$app_port '$OUT/bin/companion' healthcheck"
stop_go
# Missing key: a process with no encryption key refuses to start, without printing a secret.
(cd "$OUT/run" && go_env eve_cutover_b "$ns_b" EVE_COMPANION__SECURITY__ENCRYPTION_KEY= "$OUT/bin/companion") >"$OUT/reports/go-nokey.out" 2>&1; rc=$?
[ $rc -ne 0 ] && grep -q "ENCRYPTION_KEY" "$OUT/reports/go-nokey.out" && ! grep -q "$pw" "$OUT/reports/go-nokey.out" && check "Go refuses to start without an encryption key, and prints no secret" ok || check "Go without a key" bad

# --- D. fresh Redis after the reset --------------------------------------------------------------
say "== D: fresh Redis after the reset"
before_exec=$(pg eve_cutover_b -c "SELECT count(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'")
phase redis-flush bash -c "$ENGINE exec $redis_name redis-cli FLUSHALL"
start_go eve_cutover_b "$ns_b" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
phase go-ready-fresh-redis wait_ready && check "Go is ready again on an empty Redis" ok || check "Go ready on an empty Redis" bad
sleep 3
after_exec=$(pg eve_cutover_b -c "SELECT count(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'")
[ "$before_exec" = "$after_exec" ] && [ "$(pg eve_cutover_b -c "SELECT count(*) FROM outbox WHERE status = 'pending' AND idempotency_key LIKE 'k-%'")" = 0 ] \
  && check "an empty Redis republished no Rust-era work ($after_exec legacy executions, unchanged)" ok || check "legacy work after a Redis loss" bad
stop_go
redis SET "$legacy_ns:epoch" 1 >/dev/null; redis SET "$legacy_ns:canary" rust-era >/dev/null

# --- C. a failed carried purge --------------------------------------------------------------------
say "== C: a failed carried purge"
ns_c="eve-go-$suffix-c"
phase restore-c bash -c "COMPOSE='bash $root/scripts/rehearsal/compose-shim.sh' REHEARSAL_DB=eve_rust_src bash scripts/restore.sh '$dump_b' eve_cutover_c"
cutover eve_cutover_c "$ns_c" -accept-uncertain -apply -confirm-database eve_cutover_c >"$OUT/reports/apply-c.out" 2>&1
pg eve_cutover_c -c "ALTER TABLE inventory_snapshots RENAME TO inventory_snapshots_down" >/dev/null
start_go eve_cutover_c "$ns_c" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
wait_ready; rc=$?
purges=$(pg eve_cutover_c -c "SELECT count(*) FROM grants_pending_purges")
[ $rc -eq 0 ] && [ "$purges" = 1 ] && check "with the purge target down, Go still starts and the purge stays owed" ok || check "failed purge stays owed" bad
stop_go
pg eve_cutover_c -c "ALTER TABLE inventory_snapshots_down RENAME TO inventory_snapshots" >/dev/null
start_go eve_cutover_c "$ns_c" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
wait_ready
[ "$(pg eve_cutover_c -c "SELECT count(*) FROM grants_pending_purges")" = 0 ] && [ "$(pg eve_cutover_c -c "SELECT count(*) FROM accounts_pending_removals")" = 0 ] \
  && check "the next start finishes the owed purge and removal" ok || { check "owed purge finished" bad; for f in "$OUT"/reports/go-start-*-eve_cutover_c.log; do tail -n 3 "$f" | cut -c1-300 | tee -a "$LOG"; done; }
stop_go
pg postgres -c "DROP DATABASE eve_cutover_c WITH (FORCE)" >/dev/null

# --- E. a Go-era backup restores with no Rust ------------------------------------------------------
say "== E: a Go-era backup restored without Rust"
ns_e="eve-go-$suffix-e"
phase backup-go compose eve_cutover_b bash scripts/backup.sh "$OUT/backups"
dump_go=$(ls -t "$OUT/backups"/companion-*.dump | head -1)
# A PATH with no Rust toolchain: only the system directories, the built binaries and nothing else.
norust_path="$OUT/bin:/usr/local/bin:/usr/bin:/bin"
restore_norust() {
  env -i HOME="$HOME" XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-}" PATH="$norust_path" REHEARSAL_PG="$pg_name" REHEARSAL_ENGINE="$ENGINE" REHEARSAL_DB=eve_cutover_b \
    COMPOSE="bash $root/scripts/rehearsal/compose-shim.sh" bash -c '
      ! command -v cargo >/dev/null && ! command -v rustc >/dev/null && ! command -v rustup >/dev/null || { echo "a Rust tool is on the PATH"; exit 9; }
      bash scripts/restore.sh "'"$dump_go"'" eve_go_restore'
}
phase restore-go restore_norust && check "a Go-era backup restores with no Rust toolchain on the PATH (checksums verified)" ok || check "Go-era restore without Rust" bad
phase verify-go-restore bash -c "CUTOVER_DATABASE_URL='$(url eve_go_restore)' CUTOVER_REDIS_URL=redis://127.0.0.1:$redis_port '$OUT/bin/cutover' -expect-database eve_go_restore -legacy-namespace '$legacy_ns' -new-namespace '$ns_b' -migrations-dir migrations/postgres"
[ $? -eq 0 ] && grep -qi "already-complete" "$OUT/reports/verify-go-restore.out" && check "the restored Go-era copy reports the cutover complete (read-only)" ok || check "restored copy reports complete" bad
[ "$(carried_digest eve_go_restore "$stable")" = "$src_stable" ] && check "the restored Go-era copy still carries the business records unchanged" ok || check "restored copy carried tables" bad
# With the cutover gate on and a different namespace, the restored copy is refused (restore step 3 selects a fresh one).
start_go eve_go_restore "$ns_e" EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true
wait_ready; rc=$?; stop_go
[ $rc -ne 0 ] && check "with the cutover gate on, a fresh namespace is refused (the gate belongs to the window only)" ok || check "gate refuses a fresh namespace" bad
start_go eve_go_restore "$ns_e"
phase go-ready-restored wait_ready && check "after the window (gate off), Go starts on the restored copy with a fresh namespace" ok || check "Go ready on the restored copy" bad
stop_go
pg postgres -c "DROP DATABASE eve_go_restore WITH (FORCE)" >/dev/null

say "== summary"
{ column -t -s$'\t' "$TIMES" 2>/dev/null || cat "$TIMES"; } | tee -a "$LOG"
say "downtime on the synthetic copy (run B, Rust stopped to Go ready): $((t_b1 - t_b0)) ms"
say "run A (abort and rollback) total: $((t_a1 - t_a0)) ms, rollback alone: $((t_a1 - t_rb0)) ms"
say "THIS RUN IS SYNTHETIC: real-data timing is not measured."
say "output directory: $OUT"
if [ "$fails" -eq 0 ]; then say "REHEARSAL: all checks passed"; exit 0; fi
say "REHEARSAL: $fails check(s) FAILED"; exit 1
