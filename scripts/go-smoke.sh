#!/usr/bin/env bash
# Smoke test of compose.yaml (the isolated Go deployment, ADR 0040) in a project of its own:
# own name, own volumes, random loopback port, fake credentials. It never touches a real
# deployment or any env file.
#
#   bash scripts/go-smoke.sh
#
# Prints one PASS / FAIL line per check; exit status 1 on any FAIL.
set -u
cd "$(dirname "$0")/.."

BASE=${COMPOSE:-docker compose}
ENGINE=${ENGINE:-docker}
export COMPANION_GO_IMAGE=eve-companion-go:local
PROJECT="eve-go-smoke-$$"
WORK=$(mktemp -d)
PORT=${COMPANION_HOST_PORT:-$((20000 + RANDOM % 20000))}
fail=0
# The shipped history: one file per migration, so the checks below never go stale.
NMIG=$(ls migrations/postgres/*.sql | wc -l | tr -d " ")

pass()   { echo "PASS    $*"; }
failed() { echo "FAIL    $*"; fail=1; }

# A password made up for this project only; the volume is named after the project so `down -v`
# can never reach a real deployment's data.
PGPASS=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
ENV_FILE=$WORK/smoke.env
cat >"$ENV_FILE" <<EOT
EVE_COMPANION__APP__ENVIRONMENT=development
EVE_COMPANION__APP__PUBLIC_BASE_URL=http://localhost:$PORT
EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS=5
EVE_COMPANION__DISCORD__APPLICATION_ID=123456789012345678
EVE_COMPANION__DISCORD__BOT_TOKEN=smoke-fake-token-not-a-secret
EVE_COMPANION__EVE__CLIENT_ID=smoke
EVE_COMPANION__EVE__CLIENT_SECRET=smoke-fake-secret
EVE_COMPANION__EVE__REDIRECT_URI=http://localhost:$PORT/auth/callback
EVE_COMPANION__SECURITY__ENCRYPTION_KEY=BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=
EVE_COMPANION__WEB__ENABLED=true
EOT

compose() {
  POSTGRES_PASSWORD="$PGPASS" COMPANION_POSTGRES_VOLUME="$PROJECT-pg" COMPANION_ENV_FILE="$ENV_FILE" \
    COMPANION_HOST_PORT="$PORT" $BASE -f compose.yaml -p "$PROJECT" "$@"
}
cleanup() { compose down -v --remove-orphans >/dev/null 2>&1; rm -rf "$WORK"; }
trap cleanup EXIT

if compose config --quiet 2>"$WORK/config.err"; then pass "compose config renders"; else failed "compose config: $(head -3 "$WORK/config.err")"; fi
if compose build migrate >"$WORK/build.log" 2>&1; then pass "the Go image builds"; else failed "image build"; tail -15 "$WORK/build.log"; exit 1; fi

psql_app() { compose exec -T postgres psql -U eve_companion -d "${DB:-eve_companion}" -X -q -tA -v ON_ERROR_STOP=1 "$@"; }

# 1. One designated migrator: `migrate` runs first and exits 0; the application starts after it.
compose up -d companion >/dev/null 2>&1
ok=0
for _ in $(seq 1 90); do curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && { ok=1; break; }; sleep 1; done
[ "$ok" = 1 ] && pass "/healthz 200" || { failed "the application did not serve /healthz"; compose logs --tail 20 companion 2>&1 | tail -20; }
mig_code=$(compose ps -a migrate --format '{{.ExitCode}}' 2>/dev/null | head -1)
[ "$mig_code" = 0 ] && pass "the migrate service finished with exit 0" || failed "migrate exit code '$mig_code'"
compose logs migrate 2>&1 | grep -q "migrate: applied $NMIG of $NMIG" && pass "migrate applied the whole history" || failed "migrate did not report $NMIG of $NMIG"
[ "$(psql_app -c 'SELECT count(*) FILTER (WHERE success) || '"'"'/'"'"' || count(*) FROM _sqlx_migrations')" = $NMIG/$NMIG ] \
  && pass "history holds $NMIG successful rows" || failed "unexpected migration history"
compose logs companion 2>&1 | grep -q 'migration applied' && failed "the application migrated although the migrator owns the schema" || pass "the application did not migrate (MIGRATE_ON_START=false)"
curl -fsS "http://127.0.0.1:$PORT/readyz" 2>/dev/null | grep -qx ready && pass "/readyz 200" || failed "/readyz not ready"
curl -fsS "http://127.0.0.1:$PORT/metrics" 2>/dev/null | grep -q '^db_pool_connections' && pass "/metrics serves pool metrics" || failed "/metrics missing pool metrics"
code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/app/today"); [ "$code" = 200 ] && pass "the web shell is served at /app/today" || failed "/app/today answered $code"
code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/api/v1/monitoring/overview"); [ "$code" = 404 ] && pass "monitoring routes answer 404 without an authorizer" || failed "monitoring answered $code"
logs=$(compose logs 2>&1)
if echo "$logs" | grep -q 'smoke-fake'; then failed "a secret appears in the logs"; else pass "no secret in the logs"; fi
if echo "$logs" | grep -qF "$PGPASS"; then failed "the database password appears in the logs"; else pass "no database password in the logs"; fi

# 2. Runtime user and read-only filesystem.
cid=$(compose ps -q companion | head -1)
[ "$($ENGINE inspect "$cid" --format '{{.Config.User}}' 2>/dev/null)" = 65532:65532 ] \
  && pass "runs as uid 65532" || failed "the container does not run as 65532"
[ "$($ENGINE inspect "$cid" --format '{{.HostConfig.ReadonlyRootfs}}' 2>/dev/null)" = true ] \
  && pass "the root filesystem is read-only" || failed "the root filesystem is writable"

# 3. A server that does not own the schema refuses a database nobody migrated.
psql_app -c 'CREATE DATABASE smoke_empty' >/dev/null 2>&1
# The database is chosen through COMPANION_DB_NAME, not a -e flag: on a failure the Compose
# provider prints the whole command line, and a password on it would end up in this output.
out=$(COMPANION_DB_NAME=smoke_empty compose run --rm --no-deps -T companion 2>&1); code=$?
if [ "$code" != 0 ] && echo "$out" | grep -q 'companion migrate'; then pass "an unmigrated database is refused with a pointer to \`companion migrate\`"; else failed "unmigrated database: exit $code"; echo "$out" | tail -3; fi
echo "$out" | grep -qF "$PGPASS" && failed "the failure output holds the database password" || pass "the failure output holds no database password"

# 4. Backup, then restore into a new database; the Go migrator finds nothing to do on it.
export COMPOSE="$BASE -f compose.yaml -p $PROJECT"
export POSTGRES_PASSWORD="$PGPASS" COMPANION_POSTGRES_VOLUME="$PROJECT-pg" COMPANION_ENV_FILE="$ENV_FILE" COMPANION_HOST_PORT="$PORT"
if bash scripts/backup.sh "$WORK/backups" >"$WORK/backup.log" 2>&1; then
  pass "backup.sh dumps the Go deployment"
  dump=$(ls "$WORK"/backups/*.dump)
  if DRILL=1 bash scripts/restore.sh "$dump" smoke_drill >"$WORK/restore.log" 2>&1 && grep -q 'migration checksums match' "$WORK/restore.log"; then
    pass "restore.sh drill passes, including the SHA-384 comparison with the shipped files"
  else failed "restore drill"; tail -5 "$WORK/restore.log"; fi
  if bash scripts/restore.sh "$dump" smoke_restored >"$WORK/restore2.log" 2>&1; then
    out=$(COMPANION_DB_NAME=smoke_restored compose run --rm --no-deps -T migrate 2>&1)
    echo "$out" | grep -q "migrate: applied 0 of $NMIG" && pass "the Go migrator finds a restored database complete" || { failed "migrate on the restored database"; echo "$out" | tail -3; }
  else failed "restore into smoke_restored"; tail -5 "$WORK/restore2.log"; fi
else
  failed "backup (see tail below)"; tail -5 "$WORK/backup.log"
fi

# 4b. Work evidence and recovery (G02.6). The running application dispatches an outbox row. The row
# is written to the auth-refresh queue, which only the grants module consumes and grants are off in
# this deployment, so the message waits in its stream. A queue with a handler would dead-letter the
# unregistered smoke job: the colonies tick made the maintenance queue one of those in G05 and the
# catalog refresh did the same to the static-data queue in G06.7D. After a
# backup and restore into a new database, a new application on a fresh Redis namespace republishes
# it exactly once.
report() { compose run --rm --no-deps -T "$@" companion work-report 2>/dev/null; }
rep=$(report)
echo "$rep" | grep -q '"available":true' && pass "work-report reads PostgreSQL and Redis" || { failed "work-report"; echo "$rep" | head -3; }
now=$(date +%s%3N)
ev='{"job_id":"00000000-0000-4000-8000-000000000001","job_type":"SmokeUnregistered","schema_version":1,"created_at":'"$now"',"scheduled_for":'"$now"',"attempt":0,"correlation_id":"00000000-0000-4000-8000-000000000002","idempotency_key":"smoke-1","payload":{}}'
psql_app -c "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at) VALUES ('smoke-event-1', 'smoke.event', 'jobs:auth:refresh', \$q\$$ev\$q\$, 'smoke-1', 'pending', $now, $now)" >/dev/null 2>&1 \
  && pass "an outbox event was written" || failed "could not write the outbox event"
published=0
for _ in $(seq 1 30); do
  rep=$(report); echo "$rep" | grep -q '"AuthRefresh":1' && echo "$rep" | grep -q '"status":"published"' && { published=1; break; }; sleep 1
done
[ "$published" = 1 ] && pass "the application published the event once (queue depth 1, outbox row published)" || { failed "the event was not published"; echo "$rep" | head -3; }
mkdir -p "$WORK/backups2"
if bash scripts/backup.sh "$WORK/backups2" >"$WORK/backup2.log" 2>&1; then
  dump2=$(ls "$WORK"/backups2/*.dump | head -1)
  if bash scripts/restore.sh "$dump2" smoke_recovered >"$WORK/restore3.log" 2>&1; then
    pass "the database with the unfinished work was restored into smoke_recovered"
    rcv=(-e EVE_COMPANION__REDIS__KEY_NAMESPACE=recovered)
    COMPANION_DB_NAME=smoke_recovered compose run -d --no-deps --name "$PROJECT-recovered" "${rcv[@]}" companion >/dev/null 2>&1
    recovered=0
    for _ in $(seq 1 60); do
      rep=$(COMPANION_DB_NAME=smoke_recovered report "${rcv[@]}")
      echo "$rep" | grep -q '"AuthRefresh":1' && { recovered=1; break; }; sleep 1
    done
    sleep 3
    rep=$(COMPANION_DB_NAME=smoke_recovered report "${rcv[@]}")
    if [ "$recovered" = 1 ] && echo "$rep" | grep -q '"AuthRefresh":1' && echo "$rep" | grep -q '"status":"published"'; then
      pass "the new deployment republished the interrupted work exactly once on a fresh Redis namespace"
    else failed "recovery after restore"; echo "$rep" | head -3; fi
    $ENGINE rm -f "$PROJECT-recovered" >/dev/null 2>&1
  else failed "restore of the second backup"; tail -5 "$WORK/restore3.log"; fi
else failed "second backup"; tail -5 "$WORK/backup2.log"; fi

# 5. Database down: the application stops with a storage error that does not leak the password,
# and is ready again once the database returns.
compose stop companion >/dev/null 2>&1
compose stop postgres >/dev/null 2>&1
out=$(compose run --rm --no-deps -T companion 2>&1); code=$?
if [ "$code" != 0 ] && echo "$out" | grep -qi 'postgres'; then pass "start without a database fails naming postgres"; else failed "start without a database: exit $code"; echo "$out" | tail -3; fi
echo "$out" | grep -qF "$PGPASS" && failed "the database password appears in the failure output" || pass "the failure output holds no database password"
compose up -d postgres >/dev/null 2>&1
compose rm -f companion >/dev/null 2>&1
compose up -d companion >/dev/null 2>&1
ok=0
for _ in $(seq 1 90); do curl -fsS "http://127.0.0.1:$PORT/readyz" >/dev/null 2>&1 && { ok=1; break; }; sleep 1; done
[ "$ok" = 1 ] && pass "ready again after the database returns" || failed "not ready after the database returned"

# 6. Graceful stop: SIGTERM ends the application within the grace period with exit 0.
start=$(date +%s)
compose stop companion >/dev/null 2>&1
code=$(compose ps -a companion --format '{{.ExitCode}}' 2>/dev/null | head -1)
elapsed=$(( $(date +%s) - start ))
if [ "$code" = 0 ] && [ "$elapsed" -lt 45 ]; then pass "stops on SIGTERM with exit 0 in ${elapsed}s"; else failed "stop exit code '$code' after ${elapsed}s"; fi

exit "$fail"
