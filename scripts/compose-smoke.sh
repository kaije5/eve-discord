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
# Never overwrite a release reference with a local smoke build.
export COMPANION_IMAGE=eve-companion:local
PROJECT="eve-smoke-$$"
WORK=$(mktemp -d)
PORT=${COMPANION_HOST_PORT:-$((20000 + RANDOM % 20000))}
fail=0

pass()    { echo "PASS    $*"; }
failed()  { echo "FAIL    $*"; fail=1; }
blocked() { echo "BLOCKED $*"; }

# The data volume has a fixed name in compose.yaml; give the smoke project its own so it can never
# touch (or delete, on `down -v`) a real deployment's volume.
compose() { COMPANION_DATA_VOLUME="$PROJECT-data" COMPANION_ENV_FILE="$ENV_FILE" COMPANION_HOST_PORT="$PORT" $COMPOSE -p "$PROJECT" "$@"; }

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

# 3. Redis: healthy, AOF on, not published.
compose up -d redis >/dev/null 2>&1
healthy=0
for _ in $(seq 1 30); do
  if compose exec -T redis redis-cli ping 2>/dev/null | grep -q PONG; then healthy=1; break; fi
  sleep 1
done
[ "$healthy" = 1 ] && pass "redis answers PING" || failed "redis did not become healthy"
if compose exec -T redis redis-cli config get appendonly 2>/dev/null | grep -qx yes; then pass "redis AOF enabled"; else failed "redis AOF is not enabled"; fi
if compose ps redis --format '{{.Ports}}' 2>/dev/null | grep -q ':'; then failed "redis publishes a port"; else pass "redis publishes no port"; fi

# 4. AOF survives recreating the container.
compose exec -T redis redis-cli set smoke-key 42 >/dev/null 2>&1
sleep 2
compose rm -sf redis >/dev/null 2>&1
compose up -d redis >/dev/null 2>&1
for _ in $(seq 1 30); do compose exec -T redis redis-cli ping 2>/dev/null | grep -q PONG && break; sleep 1; done
if [ "$(compose exec -T redis redis-cli get smoke-key 2>/dev/null | tr -d '\r')" = 42 ]; then pass "redis data survives container recreation"; else failed "redis data lost after recreation"; fi

# 5. The application.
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
  # Without credentials the application must reach SQLite and Redis, then stop at Discord login.
  state=running
  for _ in $(seq 1 60); do
    state=$(compose ps -a companion --format '{{.State}}' 2>/dev/null | head -1)
    [ "$state" = exited ] && break
    sleep 1
  done
  logs=$(compose logs companion 2>&1)
  if echo "$logs" | grep -qi 'discord login failed'; then pass "startup stops cleanly at Discord login (storage and Redis were reached first)"; else failed "expected a 'discord login failed' message"; echo "$logs" | tail -10; fi
  if echo "$logs" | grep -q 'smoke-fake'; then failed "a secret appears in the logs"; else pass "no secret in the logs"; fi
fi

# 6. Runtime user, volume and read-only filesystem.
uid=$(compose run --rm --no-deps --entrypoint id companion -u 2>/dev/null | tr -d '\r')
[ "$uid" = 10001 ] && pass "runs as uid 10001" || failed "runs as uid '$uid'"
if compose run --rm --no-deps --entrypoint sh companion -c 'touch /app/data/.w && rm /app/data/.w' >/dev/null 2>&1; then pass "data volume is writable by the app user"; else failed "data volume is not writable"; fi
if compose run --rm --no-deps --entrypoint sh companion -c 'touch /app/x' >/dev/null 2>&1; then failed "application directory is writable"; else pass "application files are read-only"; fi
# Independent of Compose's read_only flag: the image owns only /app/data to the app user.
owners=$(compose run --rm --no-deps --entrypoint stat companion -c %u /app /app/data 2>/dev/null | tr -d '\r' | tr '\n' ' ')
if [ "$owners" = "0 10001 " ]; then pass "image gives the app user only /app/data"; else failed "unexpected owners of /app and /app/data: $owners"; fi
if compose run --rm --no-deps --entrypoint ls companion /app/data 2>/dev/null | grep -q companion.db; then
  pass "SQLite file is on the data volume"
  # Exercise the actual operator-owned backup, including the UID boundary on Linux.
  if COMPANION_DATA_VOLUME="$PROJECT-data" COMPANION_ENV_FILE="$ENV_FILE" COMPANION_HOST_PORT="$PORT" \
      COMPOSE="$COMPOSE -p $PROJECT" bash scripts/backup.sh "$WORK/backups" &&
      [ "$(stat -c %a "$WORK"/backups/*.db)" = 600 ] &&
      DRILL=1 bash scripts/restore.sh "$WORK"/backups/*.db "$PROJECT-restore"; then
    pass "private host backup restores into a disposable volume"
  else
    failed "backup and restore drill"
  fi
else
  [ "$AUTH" = 1 ] && failed "no SQLite file on the data volume" || blocked "SQLite file check (the fake-credential run may stop before it exists)"
fi

# 7. Graceful stop: SIGTERM must end the app within the stop grace period, not by SIGKILL.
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
