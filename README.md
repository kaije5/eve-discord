<img src="assets/icon.svg" width="64" height="64" alt="">

# EVE Companion

A personal Discord application that links your EVE Online character and sends private notifications, starting with market price alerts. A Go modular monolith (`backend/`) with a React web application (`apps/web`) so new use cases can be added as modules. The Rust implementation it replaced was retired in G08 ([ADR 0045](docs/adr/0045-retire-the-rust-backend.md)); it stays in Git history under the tag `rust-l02-final`.

Status: under construction. See `docs/project-status.md`.

## Build and test
```
cd backend
gofmt -l .                       # must print nothing
go vet ./...
go run ./cmd/importcheck .       # package boundaries
go test -race -count=1 ./...     # database and Redis tests need TEST_POSTGRES_URL and TEST_REDIS_URL
cd .. && bash scripts/check-docs.sh
```
The Go version is pinned in `backend/go.mod`. Web: `cd apps/web && pnpm install --frozen-lockfile && pnpm typecheck && pnpm test`.

## Documentation
Start at [docs/README.md](docs/README.md). Instructions for contributors and coding agents: [AGENTS.md](AGENTS.md).
