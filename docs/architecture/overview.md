# Architecture overview

Authoritative source for the system context, runtime shape and startup and shutdown behavior.

Status: startup, shutdown and `/healthz` implemented in Phase 1. Everything else is planned; see the approved design `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` for the target architecture.

## Runtime shape (Phase 1)
One process, `companion`, with:
- typed configuration loaded at startup (`apps/companion/src/config`, keys in `docs/operations/configuration.md`);
- structured logging (`crates/observability`, `docs/operations/observability.md`);
- an Axum HTTP server serving `GET /healthz` (liveness only).

Later phases add the platform crates and modules described in the design (storage, jobs, Discord, EVE, `accounts`, `market-alerts`).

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
    Main->>Srv: bind(bind_addr)
    Srv-->>Main: error "cannot bind", exit 1
    Main->>Srv: serve(shutdown token, grace)
    Sig-->>Srv: cancel token on SIGTERM or Ctrl-C
    Srv-->>Main: drain in-flight requests up to shutdown_timeout, exit 0
```
- Handlers are installed before binding, so an early signal cancels the token instead of killing the process; `serve` then returns immediately.
- On cancel the server stops accepting connections and waits for in-flight requests for at most `APP__SHUTDOWN_TIMEOUT_SECS`; after that the handlers of remaining requests are cancelled (clients receive `503`), connections get up to one more second to flush, and the process still exits 0. A connection that is idle or holds a half-sent request is not a running handler; it is closed when the process exits.
- Exit codes: `0` clean shutdown, `1` configuration, bind or serve failure (message on standard error, never containing secrets).

## Health
`/healthz` returns `200 ok` while the process serves HTTP. It checks no dependency, so an upstream outage never marks the process unhealthy. Readiness (`/readyz`) arrives in Phase 7.
