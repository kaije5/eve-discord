# Architecture overview

> **Go migration ([ADR 0040](../adr/0040-go-backend-migration.md)).** This document describes the Rust backend (L02 reference). The Go replacement in `backend/` follows the same boundaries with checked package imports; its rules are added in G01. Both backends share the PostgreSQL schema.

Authoritative source for the system context, runtime shape and startup and shutdown behavior.

Status: startup, shutdown and `/healthz` implemented in Phase 1; storage and the job system wired in Phase 2. Everything else is planned; see the approved design `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` for the target architecture.

## Runtime shape (Phase 2)
One process, `companion`, with:
- typed configuration loaded at startup (`apps/companion/src/config`, keys in `docs/operations/configuration.md`);
- structured logging (`crates/observability`, `docs/operations/observability.md`);
- an Axum HTTP server serving `GET /healthz` (liveness only);
- PostgreSQL through `platform-storage` (migrations applied at startup);
- the job system from `platform-jobs`: a worker supervisor, an outbox dispatcher and a scheduler, all backed by Redis Streams (see [worker architecture](worker-architecture.md)).

Later phases add the remaining platform crates and modules (Discord, EVE, `accounts`, `market-alerts`). The enabled-module list is `runtime::modules()` in `apps/companion`; it is empty in Phase 2.

## Startup and shutdown
```mermaid
sequenceDiagram
    participant Main as main
    participant Cfg as AppConfig
    participant Log as init_tracing
    participant Sig as signal listener
    participant Srv as HTTP server
    Main->>Cfg: load() (env, optional .env)
    Cfg-->>Main: error names the key, exit 1
    Main->>Log: init_tracing(level, format)
    Main->>Sig: install SIGTERM/SIGINT handlers
    Main->>Main: open PostgreSQL and migrate, connect Redis, ensure stream groups, reconcile outbox
    Main->>Srv: bind(bind_addr)
    Srv-->>Main: error "cannot bind", exit 1
    Main->>Srv: spawn HTTP, supervisor, dispatcher, scheduler
    Sig-->>Srv: cancel token on SIGTERM or Ctrl-C
    Srv-->>Main: drain in-flight requests up to shutdown_timeout, exit 0
```
- Handlers are installed before binding, so an early signal cancels the token instead of killing the process; `serve` then returns immediately.
- On cancel the server stops accepting connections and waits for in-flight requests for at most `APP__SHUTDOWN_TIMEOUT_SECS`; after that the handlers of remaining requests are cancelled (clients receive `503`), connections get up to one more second to flush, and the process still exits 0. A connection that is idle or holds a half-sent request is not a running handler; it is closed when the process exits.
- Startup fails fast, naming the dependency, when PostgreSQL cannot be reached or migrated or Redis cannot be reached. Messages never contain the Redis URL.
- Shutdown order: the token is cancelled; HTTP stops accepting and the supervisor stops reading, then both drain for at most `APP__SHUTDOWN_TIMEOUT_SECS`; only then are the dispatcher and scheduler stopped (so results finished during the drain still publish), and SQLite is closed.
- Exit codes: `0` clean shutdown, `1` configuration, dependency, bind or serve failure (message on standard error, never containing secrets).

## Health
`/healthz` returns `200 ok` while the process serves HTTP. It checks no dependency, so an upstream outage never marks the process unhealthy. Readiness (`/readyz`) arrives in Phase 7.
