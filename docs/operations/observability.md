# Observability

Authoritative source for log fields, metrics, health endpoints and operational alerts.

Status: logging implemented in Phase 1. Metrics, `/readyz` and `/metrics` planned, Phase 7.

## Logging
Structured logs use `tracing` through `observability::init_tracing(level, format)`. `format` is `json` (one JSON object per event, for production) or `pretty` (development). `level` is one of `trace`, `debug`, `info`, `warn`, `error`; anything else fails startup with an error naming the value. Logs go to standard error. A second initialization returns `InitError::AlreadyInitialized`; it never panics.

### Required context fields
Every job and worker event carries, as structured fields: `job_id`, `correlation_id`, `worker_type`, `attempt`, `duration_ms` (on completion), `esi_endpoint_category` (for ESI calls) and `result` (classification such as `ok`, `retry`, `permanent_failure`, `rate_limited`). Use spans so the fields attach to every event inside the job. Never use a Discord user ID, character name or alert ID as a metric label; they may appear in logs only where needed for diagnosis.

### Redaction rule
Secrets never reach logs: Discord bot token, EVE client secret, OAuth access and refresh tokens, the encryption key, authorization codes and PKCE verifiers. Hold them in `secrecy` types, whose `Debug` prints `[REDACTED]`, and never format them into messages or fields. Configuration errors name the key, never the value.

## Health and metrics (planned, Phase 7)
- `/healthz` is liveness: the process is running and serving HTTP. It checks no dependency. It exists from Phase 1.
- `/readyz` is readiness: SQLite is reachable and migrated, Redis is reachable. A temporary upstream (Discord, ESI) outage does not make the process unready and never restarts it.
- `/metrics` exposes Prometheus metrics: the table in the master prompt section 22 with low-cardinality labels only.
