# Dependency graph

Authoritative source for the package dependency rules of the Go backend ([ADR 0003](../adr/0003-workspace-boundaries.md), [ADR 0040](../adr/0040-go-backend-migration.md)). The Rust crate graph this page used to show was retired in G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)); it is in Git history (tag `rust-l02-final`).

Status: current. `go run ./cmd/importcheck .` in `backend/` checks every rule below on the real import graph, test imports included, and CI fails on a violation (`internal/archcheck`).

## Layers
```mermaid
graph TD
    cmd[cmd/*] --> app[internal/app]
    app --> adapters
    app --> application
    adapters[modules/*/adapters] --> application[modules/*/application]
    adapters --> platform[internal/platform]
    application --> domain[modules/*/domain]
    application --> kernel[internal/kernel]
    domain --> kernel
    adapters --> kernel
    platform --> kernel
```
- `internal/kernel` imports only `kernel` packages (tests may use `rapid`).
- `domain` imports `kernel` and its own module's `domain`.
- `application` imports `kernel` and its own module's `domain` and `application`.
- `adapters` import `kernel`, `internal/platform`, third-party libraries (pgx, go-redis, Discord) and their own module. The platform packages are where pgx, go-redis and the HTTP and Discord clients are wrapped.
- `internal/platform` imports `kernel` and other platform packages.
- A module never imports another module, directly or through a helper package. Modules cooperate through `kernel` ports and events, wired in `internal/app`.
- Only `cmd` imports `internal/app`. `internal/testkit` is for tests only. Only adapters, platform and the composition root may mint actors (`internal/kernel/authority`).
- A package under `internal/modules/<name>` that is not `domain`, `application` or `adapters` is a violation.

## Modules
`accounts`, `colonies`, `contracts`, `finance`, `grants`, `industry`, `inventory`, `logistics`, `marketalerts`, `marketdata`, `planning`, `today` (`backend/internal/modules/`). Their cross-module needs (for example account deletion, shared market data, attention items) go through ports declared in `internal/kernel/*` and implemented or adapted in `internal/app`.
