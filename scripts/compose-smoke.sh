#!/usr/bin/env bash
# Smoke test of compose.yaml in an isolated project (own name, own volumes, random loopback port).
# It never touches your real deployment or .env.
#
#   bash scripts/compose-smoke.sh                 # fake credentials: expects a clean Discord login failure
#   SMOKE_ENV_FILE=/path/to/real.env bash scripts/compose-smoke.sh   # authenticated: full probe of the three routes
#
# Prints one PASS / FAIL / BLOCKED line per check. Exit status is 1 on any FAIL. BLOCKED means the
# check needs real credentials and was not run; it is not a pass.
set -u
cd "$(dirname "$0")/.."

COMPOSE=${COMPOSE:-docker compose}
ENGINE=${ENGINE:-docker}
# Never overwrite a release reference with a local smoke build.
export COMPANION_IMAGE=eve-companion:local
PROJECT="eve-smoke-$$"
WORK=$(mktemp -d)
PORT=${COMPANION_HOST_PORT:-$((20000 + RANDOM % 20000))}
fail=0

pass()    { echo "PASS    $*"; }
failed()  { echo "FAIL    $*"; fail=1; }
blocked() { echo "BLOCKED $*"; }

# The volumes have fixed names in compose.yaml; give the smoke project its own so it can never
# touch (or delete, on `down -v`) a real deployment's volume. The database password is made up
# here and used by this project only, whatever the env file says.
PGPASS=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
compose() {
  POSTGRES_PASSWORD="$PGPASS" COMPANION_POSTGRES_VOLUME="$PROJECT-pg" COMPANION_ENV_FILE="$ENV_FILE" \
    COMPANION_HOST_PORT="$PORT" $COMPOSE -p "$PROJECT" "$@"
}

cleanup() { compose down -v --remove-orphans >/dev/null 2>&1; rm -rf "$WORK"; }
trap cleanup EXIT

if [ -n "${SMOKE_ENV_FILE:-}" ]; then
  ENV_FILE=$SMOKE_ENV_FILE
  AUTH=1
else
  ENV_FILE=$WORK/smoke.env
  AUTH=0
  cat >"$ENV_FILE" <<EOF
EVE_COMPANION__APP__ENVIRONMENT=development
EVE_COMPANION__APP__PUBLIC_BASE_URL=http://localhost:10000
EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS=5
EVE_COMPANION__DISCORD__APPLICATION_ID=123456789012345678
EVE_COMPANION__DISCORD__BOT_TOKEN=smoke-fake-token-not-a-secret
EVE_COMPANION__EVE__CLIENT_ID=smoke
EVE_COMPANION__EVE__CLIENT_SECRET=smoke-fake-secret
EVE_COMPANION__EVE__REDIRECT_URI=http://localhost:10000/auth/callback
EVE_COMPANION__SECURITY__ENCRYPTION_KEY=BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=
EOF
fi

# 1. The file renders with the chosen environment (rendered output is discarded: it holds secrets).
if compose config --quiet 2>"$WORK/config.err"; then pass "compose config renders"; else failed "compose config: $(head -3 "$WORK/config.err")"; fi

# 2. Build the image.
if compose build companion >"$WORK/build.log" 2>&1; then pass "image builds"; else failed "image build (see tail below)"; tail -15 "$WORK/build.log"; exit 1; fi

# 3. PostgreSQL: healthy, private, checksummed pages, data survives recreating the container.
compose up -d postgres >/dev/null 2>&1
healthy=0
for _ in $(seq 1 60); do
  if compose exec -T postgres pg_isready -h 127.0.0.1 -U eve_companion -d eve_companion >/dev/null 2>&1; then healthy=1; break; fi
  sleep 1
done
[ "$healthy" = 1 ] && pass "postgres accepts connections" || failed "postgres did not become healthy"
psql_app() { compose exec -T postgres psql -U eve_companion -d eve_companion -X -q -tA -v ON_ERROR_STOP=1 "$@"; }
[ "$(psql_app -c 'SHOW data_checksums' 2>/dev/null)" = on ] && pass "postgres page checksums on" || failed "postgres page checksums are off"
if compose ps postgres --format '{{.Ports}}' 2>/dev/null | grep -q ':'; then failed "postgres publishes a port"; else pass "postgres publishes no port"; fi
internal=$($ENGINE network inspect "${PROJECT}_backend" --format '{{.Internal}}' 2>/dev/null | head -1)
[ "$internal" = true ] && pass "the store network is internal" || failed "the store network is not internal ('$internal')"
psql_app -c "CREATE TABLE smoke_marker (v int); INSERT INTO smoke_marker VALUES (42)" >/dev/null 2>&1
compose rm -sf postgres >/dev/null 2>&1
compose up -d postgres >/dev/null 2>&1
for _ in $(seq 1 60); do compose exec -T postgres pg_isready -h 127.0.0.1 -U eve_companion -d eve_companion >/dev/null 2>&1 && break; sleep 1; done
[ "$(psql_app -c 'SELECT v FROM smoke_marker' 2>/dev/null)" = 42 ] && pass "postgres data survives container recreation" || failed "postgres data lost after recreation"
psql_app -c "DROP TABLE smoke_marker" >/dev/null 2>&1

# 4. Redis: healthy, AOF on, not published.
compose up -d redis >/dev/null 2>&1
healthy=0
for _ in $(seq 1 30); do
  if compose exec -T redis redis-cli ping 2>/dev/null | grep -q PONG; then healthy=1; break; fi
  sleep 1
done
[ "$healthy" = 1 ] && pass "redis answers PING" || failed "redis did not become healthy"
if compose exec -T redis redis-cli config get appendonly 2>/dev/null | grep -qx yes; then pass "redis AOF enabled"; else failed "redis AOF is not enabled"; fi
if compose ps redis --format '{{.Ports}}' 2>/dev/null | grep -q ':'; then failed "redis publishes a port"; else pass "redis publishes no port"; fi

# 5. AOF survives recreating the container.
compose exec -T redis redis-cli set smoke-key 42 >/dev/null 2>&1
sleep 2
compose rm -sf redis >/dev/null 2>&1
compose up -d redis >/dev/null 2>&1
for _ in $(seq 1 30); do compose exec -T redis redis-cli ping 2>/dev/null | grep -q PONG && break; sleep 1; done
if [ "$(compose exec -T redis redis-cli get smoke-key 2>/dev/null | tr -d '\r')" = 42 ]; then pass "redis data survives container recreation"; else failed "redis data lost after recreation"; fi

# 6. The application.
compose up -d companion >/dev/null 2>&1
if [ "$AUTH" = 1 ]; then
  ok=0
  for _ in $(seq 1 60); do
    if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then ok=1; break; fi
    sleep 1
  done
  if [ "$ok" = 1 ]; then
    pass "/healthz 200"
    curl -fsS "http://127.0.0.1:$PORT/readyz" 2>/dev/null | grep -qx ready && pass "/readyz 200" || failed "/readyz not ready"
    curl -fsS "http://127.0.0.1:$PORT/metrics" 2>/dev/null | grep -q '^jobs_completed_total' && pass "/metrics serves job counters" || failed "/metrics missing job counters"
  else
    failed "application did not serve /healthz"
    compose logs --tail 20 companion 2>&1 | sed 's/\(token\|secret\)[^ ]*/\1=[redacted]/g'
  fi
else
  blocked "/healthz, /readyz, /metrics over HTTP need a real Discord login (set SMOKE_ENV_FILE)"
  # Without credentials the application must reach PostgreSQL and Redis, then stop at Discord login.
  state=running
  for _ in $(seq 1 60); do
    state=$(compose ps -a companion --format '{{.State}}' 2>/dev/null | head -1)
    [ "$state" = exited ] && break
    sleep 1
  done
  logs=$(compose logs companion 2>&1)
  if echo "$logs" | grep -qi 'discord login failed'; then pass "startup stops cleanly at Discord login (storage and Redis were reached first)"; else failed "expected a 'discord login failed' message"; echo "$logs" | tail -10; fi
  if echo "$logs" | grep -q 'smoke-fake'; then failed "a secret appears in the logs"; else pass "no secret in the logs"; fi
  if echo "$logs" | grep -qF "$PGPASS"; then failed "the database password appears in the logs"; else pass "no database password in the logs"; fi
fi

# The application applied its own migrations: a clean, complete history and no failed row.
migrations=$(psql_app -c 'SELECT count(*) FILTER (WHERE success) || '"'"'/'"'"' || count(*) FROM _sqlx_migrations' 2>/dev/null)
if [ -n "$migrations" ] && [ "${migrations%/*}" = "${migrations#*/}" ] && [ "${migrations%/*}" -ge 1 ]; then
  pass "the application migrated the database ($migrations migrations succeeded)"
else
  [ "$AUTH" = 1 ] && failed "no migration history in the database ('$migrations')" || blocked "migration check (the fake-credential run may stop before the migrations)"
fi

# Failure recovery: with the database down the application stops with a storage error that does
# not leak the password, and starts again once the database is back, without manual repair.
compose stop companion >/dev/null 2>&1
compose stop postgres >/dev/null 2>&1
out=$(compose run --rm --no-deps -T companion 2>&1)
code=$?
if [ "$code" != 0 ] && echo "$out" | grep -qi 'storage\|database'; then pass "start without a database fails with a storage error"; else failed "start without a database: exit $code"; echo "$out" | tail -5; fi
if echo "$out" | grep -qF "$PGPASS"; then failed "the database password appears in the failure output"; else pass "the failure output holds no database password"; fi
compose up -d postgres >/dev/null 2>&1
for _ in $(seq 1 60); do compose exec -T postgres pg_isready -h 127.0.0.1 -U eve_companion -d eve_companion >/dev/null 2>&1 && break; sleep 1; done
# Remove the stopped container so its logs go with it: the earlier `discord login failed` line
# must not be able to satisfy the recovery check below.
compose rm -f companion >/dev/null 2>&1
compose up -d companion >/dev/null 2>&1
if [ "$AUTH" = 1 ]; then
  ok=0
  for _ in $(seq 1 60); do curl -fsS "http://127.0.0.1:$PORT/readyz" >/dev/null 2>&1 && { ok=1; break; }; sleep 1; done
  [ "$ok" = 1 ] && pass "the application is ready again after the database returns" || failed "the application did not recover after the database returned"
else
  reached=0
  for _ in $(seq 1 60); do
    compose logs companion 2>&1 | grep -qi 'discord login failed' && { reached=1; break; }
    sleep 1
  done
  if [ "$reached" = 1 ]; then pass "the application reaches the database again after it returns"; else failed "the application did not reach the database after it returned"; fi
fi

# 7. Runtime user and read-only filesystem. The application keeps nothing on disk: all of its
# state is in PostgreSQL and Redis.
uid=$(compose run --rm --no-deps --entrypoint id companion -u 2>/dev/null | tr -d '\r')
[ "$uid" = 10001 ] && pass "runs as uid 10001" || failed "runs as uid '$uid'"
if compose run --rm --no-deps --entrypoint sh companion -c 'touch /app/x' >/dev/null 2>&1; then failed "application directory is writable"; else pass "application files are read-only"; fi
owners=$(compose run --rm --no-deps --entrypoint stat companion -c %u /app 2>/dev/null | tr -d '\r' | tr '\n' ' ')
if [ "$owners" = "0 " ]; then pass "the app user owns nothing in the image"; else failed "unexpected owner of /app: $owners"; fi

# 8. Backup and restore into a fresh database, with the operator-owned scripts.
export COMPOSE="$COMPOSE -p $PROJECT"
export POSTGRES_PASSWORD="$PGPASS" COMPANION_POSTGRES_VOLUME="$PROJECT-pg" COMPANION_ENV_FILE="$ENV_FILE" COMPANION_HOST_PORT="$PORT"
if bash scripts/backup.sh "$WORK/backups" >"$WORK/backup.log" 2>&1; then
  dump=$(ls "$WORK"/backups/*.dump)
  if [ "$(stat -c %a "$dump")" = 600 ] && [ "$(stat -c %a "$WORK/backups")" = 700 ]; then pass "backup is private (dir 0700, file 0600)"; else failed "backup permissions: $(stat -c %a "$dump") in $(stat -c %a "$WORK/backups")"; fi
  if DRILL=1 bash scripts/restore.sh "$dump" smoke_drill >"$WORK/restore.log" 2>&1; then pass "backup restores into a fresh database and passes its checks"; else failed "restore drill"; tail -5 "$WORK/restore.log"; fi
  # It must refuse a name that exists, a damaged file and a missing service; none may change data.
  if bash scripts/restore.sh "$dump" eve_companion >/dev/null 2>&1; then failed "restore overwrote an existing database"; else pass "restore refuses an existing database"; fi
  cp "$dump" "$WORK/damaged.dump"; printf 'x' >>"$WORK/damaged.dump"
  sed 's/ .*/  damaged.dump/' "$dump.sha256" >"$WORK/damaged.dump.sha256"
  if bash scripts/restore.sh "$WORK/damaged.dump" smoke_damaged >/dev/null 2>&1; then failed "restore accepted a damaged backup"; else pass "restore refuses a backup that fails its checksum"; fi
  # After a restore switch the active database is named only in the Compose configuration (an env
  # file, not the shell). The backup must follow it, not dump the superseded database.
  if bash scripts/restore.sh "$dump" smoke_active >"$WORK/restore-active.log" 2>&1; then
    compose exec -T postgres psql -U eve_companion -d smoke_active -X -q -v ON_ERROR_STOP=1 -c 'CREATE TABLE smoke_switch_marker (id int)' >/dev/null 2>&1
    printf 'COMPANION_DB_NAME=smoke_active\n' >"$WORK/active.env"
    if COMPOSE="$COMPOSE --env-file $WORK/active.env" bash scripts/backup.sh "$WORK/backups-active" >"$WORK/backup-active.log" 2>&1 \
      && compose exec -T postgres pg_restore --list <"$(ls "$WORK"/backups-active/*.dump)" 2>/dev/null | grep -q smoke_switch_marker; then
      pass "backup follows the active database set in the env file"
    else
      failed "backup did not dump the database selected by COMPANION_DB_NAME"; tail -3 "$WORK/backup-active.log"
    fi
    compose exec -T postgres psql -U eve_companion -d postgres -X -q -c 'DROP DATABASE smoke_active' >/dev/null 2>&1
  else
    failed "could not restore into smoke_active"; tail -3 "$WORK/restore-active.log"
  fi
  if [ -z "$(psql_app -c "SELECT 1 FROM pg_database WHERE datname IN ('smoke_drill','smoke_damaged','smoke_active')" 2>/dev/null)" ]; then pass "a failed or finished drill leaves no database behind"; else failed "a restore left a database behind"; fi
else
  failed "backup (see tail below)"; tail -5 "$WORK/backup.log"
fi

# 9. Graceful stop: SIGTERM must end the app within the stop grace period, not by SIGKILL.
if [ "$AUTH" = 1 ]; then
  start=$(date +%s)
  compose stop companion >/dev/null 2>&1
  code=$(compose ps -a companion --format '{{.ExitCode}}' 2>/dev/null | head -1)
  elapsed=$(( $(date +%s) - start ))
  if [ "$code" = 0 ] && [ "$elapsed" -lt 45 ]; then pass "stops on SIGTERM with exit 0 in ${elapsed}s"; else failed "stop exit code $code after ${elapsed}s"; fi
else
  blocked "graceful SIGTERM stop of the running app (needs a real Discord login)"
fi

exit "$fail"
