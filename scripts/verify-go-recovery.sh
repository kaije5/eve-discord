#!/usr/bin/env bash
# G08: proves that a Go-era backup restores and runs with the Go release alone, in disposable
# containers, with no production credential, no live send and no Rust toolchain.
#
#   bash scripts/verify-go-recovery.sh DUMP [REFERENCE_FINGERPRINT]
#
# DUMP is a `scripts/backup.sh` file with its .sha256 beside it. The script
#   1. starts a throwaway PostgreSQL and Redis on random loopback ports (placeholder password),
#   2. restores the dump with scripts/restore.sh (checksum, migration history, sequences, keys),
#   3. writes a fingerprint of the copy (row count per table, sums of every ISK column in
#      hundredths) to $OUT/reports/fingerprint-restored.tsv and, when REFERENCE_FINGERPRINT is
#      given, reports every difference (a fingerprint of the live database taken at the time of the
#      dump differs only in tables the running workers write; see VOLATILE below),
#   4. SCRUBS the copy: deletes every sealed grant (the only credential column), so the copy holds
#      no credential at all, and confirms none is left,
#   5. starts the Go companion on the copy with a fresh Redis namespace, a placeholder encryption
#      key, a closed ESI address, a placeholder Discord token and no Discord public key (nothing
#      can be sent or fetched), and waits for /readyz,
#   6. flushes Redis, starts again and checks the same copy recovers its queue state from
#      PostgreSQL (reconstruction) without republishing finished work,
#   7. runs the binary without an encryption key and checks it refuses and prints no secret.
# It never reads an env file, the live database, the live Redis or a real key. The only input is
# the dump. Everything it starts is removed on exit. Output: $VERIFY_OUT (default
# ~/.cache/eve-g08-verify/<time>), mode 0700.
#
# Settings: ENGINE (podman or docker, auto), PG_IMAGE, REDIS_IMAGE, VERIFY_OUT, VOLATILE.
set -u
cd "$(dirname "$0")/.."
root=$PWD

DUMP=${1:?usage: verify-go-recovery.sh DUMP [REFERENCE_FINGERPRINT]}
REF=${2:-}
DUMP=$(readlink -f "$DUMP")
ENGINE=${ENGINE:-$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)}
PG_IMAGE=${PG_IMAGE:-docker.io/library/postgres:17}
REDIS_IMAGE=${REDIS_IMAGE:-docker.io/library/redis:7.4}
# Tables the running application writes continuously: a count that differs here between a live
# fingerprint and a dump taken moments later is expected. Any other difference is a failure.
VOLATILE=${VOLATILE:-"outbox job_executions job_completion_guards scheduled_jobs monitoring_buckets monitoring_bucket_series monitoring_samples monitoring_metric_samples market_data_snapshots market_data_snapshot_levels market_data_collection_state market_data_baselines market_data_static_sync cutover.phase_log"}
stamp=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${VERIFY_OUT:-$HOME/.cache/eve-g08-verify/$stamp}
case "$OUT" in /tmp/*|/dev/shm/*) echo "refusing a RAM-backed output directory: $OUT" >&2; exit 2 ;; esac
[ -f "$DUMP" ] || { echo "no such dump: $DUMP" >&2; exit 2; }
umask 077
mkdir -p "$OUT/bin" "$OUT/run/web" "$OUT/reports"
chmod 700 "$OUT"
echo "<title>verify shell</title>" >"$OUT/run/web/index.html"

suffix="$$-$RANDOM"
pg_name="g08-vr-pg-$suffix"; redis_name="g08-vr-redis-$suffix"
free_port() { while :; do p=$((20000 + RANDOM % 30000)); (exec 3<>/dev/tcp/127.0.0.1/$p) 2>/dev/null || { echo "$p"; return; }; done; }
pg_port=$(free_port); redis_port=$(free_port); app_port=$(free_port)
pw=$(head -c 18 /dev/urandom | od -An -tx1 | tr -d ' \n')
go_pid=
cleanup() { [ -n "$go_pid" ] && kill "$go_pid" 2>/dev/null; $ENGINE rm -f "$pg_name" "$redis_name" >/dev/null 2>&1; }
trap cleanup EXIT

LOG=$OUT/verify.log; : >"$LOG"
say() { echo "$*" | tee -a "$LOG"; }
fails=0
check() { if [ "$2" = ok ]; then say "ok    $1"; else say "FAIL  $1"; fails=$((fails + 1)); fi; }

pg() { $ENGINE exec -i "$pg_name" psql -U eve_companion -d "$1" -v ON_ERROR_STOP=1 -X -q -tA "${@:2}"; }
url() { echo "postgres://eve_companion:$pw@127.0.0.1:$pg_port/$1"; }
export REHEARSAL_PG=$pg_name REHEARSAL_ENGINE=$ENGINE

say "== setup: $ENGINE, throwaway PostgreSQL and Redis (random names and ports, placeholder password)"
$ENGINE run -d --name "$pg_name" -e POSTGRES_USER=eve_companion -e POSTGRES_PASSWORD="$pw" -p "127.0.0.1:$pg_port:5432" \
  "$PG_IMAGE" -c max_connections=100 >/dev/null || exit 2
$ENGINE run -d --name "$redis_name" -p "127.0.0.1:$redis_port:6379" "$REDIS_IMAGE" >/dev/null || exit 2
for _ in $(seq 60); do $ENGINE exec "$pg_name" pg_isready -U eve_companion -d postgres >/dev/null 2>&1 && break; sleep 1; done
for _ in $(seq 30); do $ENGINE exec "$redis_name" redis-cli ping 2>/dev/null | grep -q PONG && break; sleep 1; done
redis() { $ENGINE exec "$redis_name" redis-cli "$@"; }

say "== build the Go binary from this commit ($(git rev-parse --short HEAD)); no Rust is called"
(cd backend && go build -trimpath -o "$OUT/bin/companion" ./cmd/companion) || exit 2

say "== 1. restore the dump with scripts/restore.sh (checksum, history, sequences, migration checksums)"
COMPOSE="bash $root/scripts/rehearsal/compose-shim.sh" REHEARSAL_DB=g08_restore bash scripts/restore.sh "$DUMP" g08_restore >"$OUT/reports/restore.out" 2>&1 \
  && check "restore.sh accepted the dump" ok || { check "restore.sh refused the dump" bad; tail -5 "$OUT/reports/restore.out" | tee -a "$LOG"; }
sed 's/^/      /' "$OUT/reports/restore.out" | tee -a "$LOG" >/dev/null

# 2. fingerprint: exact row count of every base table in public and cutover, and the sum of every
# ISK-like integer column. No row content leaves the database.
fingerprint() { # fingerprint DB -> TSV lines "kind<TAB>name<TAB>value<TAB>count"
  pg "$1" <<'SQL'
CREATE TEMP TABLE _fp(kind text, name text, v text, n text);
DO $$
DECLARE r record; v text; n text;
BEGIN
  FOR r IN SELECT table_schema s, table_name t FROM information_schema.tables
           WHERE table_type='BASE TABLE' AND table_schema IN ('public','cutover') ORDER BY 1,2 LOOP
    EXECUTE format('SELECT count(*)::text FROM %I.%I', r.s, r.t) INTO n;
    INSERT INTO _fp VALUES ('rows', CASE WHEN r.s='public' THEN r.t ELSE r.s||'.'||r.t END, n, n);
  END LOOP;
  FOR r IN SELECT table_name t, column_name c FROM information_schema.columns
           WHERE table_schema='public' AND data_type IN ('bigint','integer','numeric')
             AND column_name ~ '(isk|hundredths|price|amount|balance|cost|cents|value|fee|tax|profit|total)'
             AND table_name IN (SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE')
           ORDER BY 1,2 LOOP
    EXECUTE format('SELECT coalesce(sum(%I),0)::text, count(%I)::text FROM public.%I', r.c, r.c, r.t) INTO v, n;
    INSERT INTO _fp VALUES ('sum', r.t||'.'||r.c, v, n);
  END LOOP;
END $$;
SELECT kind||E'\t'||name||E'\t'||v||E'\t'||n FROM _fp ORDER BY kind, name;
SQL
}
say "== 2. fingerprint of the restored copy"
fingerprint g08_restore >"$OUT/reports/fingerprint-restored.tsv"
say "      $(grep -c '^rows' "$OUT/reports/fingerprint-restored.tsv") tables, $(grep -c '^sum' "$OUT/reports/fingerprint-restored.tsv") ISK-like columns"
migs=$(pg g08_restore -c "SELECT count(*) || ' newest=' || max(version) FROM _sqlx_migrations")
say "      migrations: $migs"
if [ -n "$REF" ]; then
  say "== 2b. compare with the reference fingerprint ($REF)"
  bad=0
  while IFS=$'\t' read -r kind name v n; do
    ref=$(awk -F'\t' -v k="$kind" -v nm="$name" '$1==k && $2==nm {print $3"\t"$4}' "$REF")
    [ "$ref" = "$v"$'\t'"$n" ] && continue
    case " $VOLATILE " in
      *" $name "*) say "      expected drift (volatile): $name ref=${ref:-absent} copy=$v" ;;
      *) say "      UNEXPECTED difference: $kind $name ref=${ref:-absent} copy=$v/$n"; bad=$((bad + 1)) ;;
    esac
  done <"$OUT/reports/fingerprint-restored.tsv"
  [ $bad -eq 0 ] && check "every non-volatile table and ISK sum equals the live reference" ok || check "$bad non-volatile difference(s) from the live reference" bad
fi

say "== 3. scrub the copy: no credential may remain"
grants_before=$(pg g08_restore -c "SELECT count(*) FROM grants_grants")
pg g08_restore -c "DELETE FROM grants_grants" >/dev/null
[ "$(pg g08_restore -c "SELECT count(*) FROM grants_grants")" = 0 ] && check "sealed grants removed from the copy ($grants_before grants; the sealing key was never present)" ok || check "grants removed" bad
# Defence in depth: no column named like a credential holds data anywhere else.
left=$(pg g08_restore -c "SELECT string_agg(table_name||'.'||column_name, ' ') FROM information_schema.columns WHERE table_schema='public' AND column_name ~ '(ciphertext|refresh|secret|password|api_key|bot_token)'")
say "      credential-like columns: ${left:-none}"
for c in $left; do t=${c%%.*}; k=${c##*.}; [ "$(pg g08_restore -c "SELECT count(*) FROM $t WHERE $k IS NOT NULL")" = 0 ] || check "credential column $c is empty" bad; done

go_env() {
  local db=$1 ns=$2; shift 2
  exec env EVE_COMPANION__APP__ENVIRONMENT=test EVE_COMPANION__APP__BIND_ADDR="127.0.0.1:$app_port" \
    EVE_COMPANION__APP__PUBLIC_BASE_URL=http://localhost:8080 EVE_COMPANION__DISCORD__APPLICATION_ID=111 \
    EVE_COMPANION__DISCORD__BOT_TOKEN=verify-placeholder EVE_COMPANION__EVE__CLIENT_ID=placeholder \
    EVE_COMPANION__EVE__CLIENT_SECRET=placeholder EVE_COMPANION__EVE__REDIRECT_URI=http://localhost:8080/auth/callback \
    EVE_COMPANION__EVE__ESI_BASE_URL=http://127.0.0.1:9 EVE_COMPANION__GRANTS__ENABLED=true EVE_COMPANION__INVENTORY__ENABLED=true \
    EVE_COMPANION__WEB__ENABLED=true EVE_COMPANION__WEB__ASSETS_DIR="$OUT/run/web" \
    EVE_COMPANION__DATABASE__URL="$(url "$db")" EVE_COMPANION__DATABASE__MIGRATIONS_DIR="$root/migrations/postgres" \
    EVE_COMPANION__REDIS__URL="redis://127.0.0.1:$redis_port" EVE_COMPANION__REDIS__KEY_NAMESPACE="$ns" \
    EVE_COMPANION__SECURITY__ENCRYPTION_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY= \
    EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS=2 "$@"
}
starts=0
start_go() { starts=$((starts + 1)); (cd "$OUT/run" && go_env "$@" "$OUT/bin/companion") >"$OUT/reports/go-start-$starts.log" 2>&1 & go_pid=$!; }
wait_ready() { for _ in $(seq 150); do [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$app_port/readyz")" = 200 ] && return 0; kill -0 "$go_pid" 2>/dev/null || return 1; sleep 0.2; done; return 1; }
stop_go() { [ -n "$go_pid" ] && { kill "$go_pid" 2>/dev/null; wait "$go_pid" 2>/dev/null; go_pid=; }; }
sends() { grep -c -i -E 'discord.*(sent|delivered)|channels/.*/messages|users/@me/channels' "$OUT/reports/go-start-$1.log" || true; }

ns1="eve-go-verify-$suffix-1"
say "== 4. start Go on the scrubbed copy, fresh Redis namespace, nothing reachable"
start_go g08_restore "$ns1"
wait_ready && check "Go is ready on the restored copy (/readyz 200)" ok || { check "Go ready on the restored copy" bad; tail -5 "$OUT/reports/go-start-1.log" | cut -c1-300 | tee -a "$LOG"; }
sleep 3
[ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$app_port/healthz")" = 200 ] && check "/healthz 200" ok || check "/healthz" bad
[ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$app_port/api/v1/me")" = 401 ] && check "a protected route rejects an unauthenticated request (401)" ok || check "protected route rejects anonymous" bad
keys1=$(redis --scan --pattern "$ns1:*" | wc -l)
say "      Redis keys created under the fresh namespace: $keys1"
[ "$(sends 1)" = 0 ] && check "no Discord send in the log" ok || check "a Discord send appears in the log" bad
grep -q "verify-placeholder\|MDEyMzQ1" "$OUT/reports/go-start-1.log" && check "log prints no secret" bad || check "log prints no secret" ok
stop_go

say "== 5. Redis reconstruction: empty Redis, same copy"
redis FLUSHALL >/dev/null
[ "$(redis dbsize | tr -dc 0-9)" = 0 ] && check "Redis emptied (all queue and cache state gone)" ok || check "Redis emptied" bad
completed_before=$(pg g08_restore -c "SELECT count(*) FROM job_completion_guards")
start_go g08_restore "$ns1"
wait_ready && check "Go is ready again on an empty Redis" ok || check "Go ready on an empty Redis" bad
sleep 3
keys2=$(redis --scan --pattern "$ns1:*" | wc -l)
[ "$keys2" -gt 0 ] && check "Redis state rebuilt from PostgreSQL ($keys2 keys under the namespace)" ok || check "Redis state rebuilt" bad
[ "$(pg g08_restore -c "SELECT count(*) FROM job_completion_guards")" -ge "$completed_before" ] && check "completion guards intact, finished work is not run again" ok || check "completion guards" bad
[ "$(sends 2)" = 0 ] && check "no Discord send after reconstruction" ok || check "send after reconstruction" bad
stop_go

say "== 6. no encryption key: refuse to start, print no secret"
(cd "$OUT/run" && go_env g08_restore "$ns1" EVE_COMPANION__SECURITY__ENCRYPTION_KEY= "$OUT/bin/companion") >"$OUT/reports/go-nokey.out" 2>&1; rc=$?
[ $rc -ne 0 ] && grep -q ENCRYPTION_KEY "$OUT/reports/go-nokey.out" && ! grep -q "$pw" "$OUT/reports/go-nokey.out" && check "refuses without a key and prints no secret" ok || check "start without a key" bad

say "== summary"
say "dump: $(basename "$DUMP") sha256 $(sha256sum "$DUMP" | cut -d' ' -f1)"
say "THE COPY WAS SCRUBBED OF GRANTS; NO REAL CREDENTIAL, DISCORD OR ESI ENDPOINT WAS USED. Output: $OUT"
if [ "$fails" -eq 0 ]; then say "VERIFY: all checks passed"; exit 0; fi
say "VERIFY: $fails check(s) FAILED"; exit 1
