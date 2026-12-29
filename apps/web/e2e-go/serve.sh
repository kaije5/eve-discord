#!/usr/bin/env bash
# Starts the Go side of the G06.2 browser journeys and waits for it to be stopped. Requires the web
# build in apps/web/dist and throwaway PostgreSQL and Redis named by TEST_POSTGRES_URL and
# TEST_REDIS_URL. Builds the test binary first so that stopping it stops the server.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
repo="$(cd "$here/../.." && pwd)"
: "${TEST_POSTGRES_URL:?TEST_POSTGRES_URL must name a throwaway PostgreSQL server}"
: "${TEST_REDIS_URL:?TEST_REDIS_URL must name a throwaway Redis server}"
[ -f "$here/dist/index.html" ] || { echo "build the web first: pnpm build" >&2; exit 1; }
work="$(mktemp -d "${TMPDIR:-/tmp}/g062-serve.XXXXXX")"
trap 'rm -rf "$work"' EXIT
(cd "$repo/backend" && go test -c -o "$work/app.test" ./internal/app)
cd "$repo/backend/internal/app"
export G062_SERVE="$work/ready.json" G062_ASSETS="$here/dist"
exec "$work/app.test" -test.run '^TestServeBrowserJourneys$' -test.count=1 -test.timeout 45m
