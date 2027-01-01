# Architecture overview

Authoritative source for the system context, runtime shape and startup and shutdown behavior of the Go backend ([ADR 0040](../adr/0040-go-backend-migration.md)). The Rust process this page once described was retired in G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)); it is in Git history (tag `rust-l02-final`). The approved design is `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md`; package rules are in the [dependency graph](dependency-graph.md).

## Runtime shape
One binary, `companion` (`backend/cmd/companion`), started as `companion serve` (the default), `companion migrate`, `companion healthcheck`, `companion work-report` or `companion db`. The server process holds:
- typed configuration loaded at startup (`backend/internal/platform/config`, keys in `docs/operations/configuration.md`);
- structured logging with `log/slog` and Prometheus-compatible metrics (`docs/operations/observability.md`);
- the HTTP server: `/healthz`, `/readyz`, `/metrics`, the web API and the built web application under `/app`;
- PostgreSQL through `internal/platform/pg` (migrations applied by `companion migrate`, or at start when `MIGRATE_ON_START` is true);
- the job system (`internal/platform/jobs`): a worker supervisor, an outbox dispatcher and a scheduler backed by Redis Streams (see [worker architecture](worker-architecture.md));
- the Discord gateway and the enabled modules, wired in `internal/app`.

## Startup and shutdown
- Configuration errors name the key and exit 1. Startup fails fast, naming the dependency, when PostgreSQL cannot be reached, the history is not fully applied (an unknown, failed or altered migration is refused) or Redis cannot be reached. Messages never contain URLs or secrets.
- SIGTERM and SIGINT start a graceful stop: the HTTP server stops accepting and the supervisor stops reading, both drain for at most the configured shutdown timeout; only then are the dispatcher and scheduler stopped, so results finished during the drain still publish.
- Exit codes: `0` clean shutdown, non-zero for configuration, dependency, bind or serve failure (message on standard error, never containing secrets).

## Health
`/healthz` returns `200 ok` while the process serves HTTP. It checks no dependency, so an upstream outage never marks the process unhealthy. Readiness (`/readyz`) checks PostgreSQL, the migration history and Redis.
