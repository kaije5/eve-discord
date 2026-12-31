# Getting started

Authoritative source for toolchain setup and the first build. The backend is Go ([ADR 0040](../adr/0040-go-backend-migration.md), [ADR 0045](../adr/0045-retire-the-rust-backend.md)); the web application is in `apps/web`.

## Prerequisites
- Go, at the version pinned in `backend/go.mod` (the toolchain line downloads it on first use).
- A throwaway PostgreSQL 17 and Redis 7 for the database tests, started with `podman` or `docker` (see [testing](testing.md)); the tests skip locally without them and fail under `CI`.
- Node and pnpm for `apps/web` (versions in `apps/web/package.json`).
- Optional: `podman` or `docker` to build the image.

## Build, test, run
```
cd backend
go build ./...
go test -race -count=1 ./...
cd .. && bash scripts/check-docs.sh
```
Run the service locally:
```
cp .env.example .env        # then edit .env
openssl rand -base64 32     # put the result in EVE_COMPANION__SECURITY__ENCRYPTION_KEY
set -a; . ./.env; set +a
(cd backend && go run ./cmd/companion)
curl -s localhost:8080/healthz   # prints: ok
```
Press Ctrl-C (or send SIGTERM) to stop; the process drains in-flight requests first. `.env` is git-ignored. Configuration keys: [configuration](../operations/configuration.md).

## Before opening a change
Run the commands in `AGENTS.md`. Behavior changes update the matching document in `docs/`.
