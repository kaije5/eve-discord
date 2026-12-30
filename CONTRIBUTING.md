# Contributing

Read `AGENTS.md` first; it applies to people and coding agents alike.

Before opening a pull request run, in `backend/`:

```
gofmt -l .
go vet ./...
go run ./cmd/importcheck .
go test -race -count=1 ./...
```

and from the repository root `bash scripts/check-docs.sh`. Database and Redis tests need `TEST_POSTGRES_URL` and `TEST_REDIS_URL` (throwaway containers only, see `docs/development/testing.md`). Web changes also run `pnpm typecheck`, `pnpm test`, `pnpm build` and `pnpm e2e` in `apps/web`.

Write tests first, update the documentation that describes any behavior you change, and add an ADR for architectural decisions.
