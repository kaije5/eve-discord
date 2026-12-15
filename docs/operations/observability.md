# Observability

Authoritative source for log fields, metrics, health endpoints and operational alerts.

Status: logging implemented in Phase 1. `/readyz` and a first `/metrics` slice (job counters) implemented in Phase 7 step 1. The rest of the §22 metric inventory is still open (see below).

## Logging
Structured logs use `tracing` through `observability::init_tracing(level, format)`. `format` is `json` (one JSON object per event, for production) or `pretty` (development). `level` is one of `trace`, `debug`, `info`, `warn`, `error`; anything else fails startup with an error naming the value. Logs go to standard error. A second initialization returns `InitError::AlreadyInitialized`; it never panics.

### Required context fields
Every job and worker event carries, as structured fields: `job_id`, `correlation_id`, `worker_type`, `attempt`, `duration_ms` (on completion), `esi_endpoint_category` (for ESI calls) and `result` (classification such as `ok`, `retry`, `permanent_failure`, `rate_limited`). Use spans so the fields attach to every event inside the job. Never use a Discord user ID, character name or alert ID as a metric label; they may appear in logs only where needed for diagnosis.

### Redaction rule
Secrets never reach logs: Discord bot token, EVE client secret, OAuth access and refresh tokens, the encryption key, authorization codes and PKCE verifiers. Hold them in `secrecy` types, whose `Debug` prints `[REDACTED]`, and never format them into messages or fields. Configuration errors name the key, never the value.

## Health and metrics
- `/healthz` is liveness: the process is running and serving HTTP. It checks no dependency.
- `/readyz` is readiness: SQLite answers and has applied migrations; Redis answers `PING`. Each probe has a 2 s timeout. Failure returns 503 with `not ready: <names>` (`sqlite`, `redis`) and nothing else; recovery returns 200 without a restart. Discord and ESI outages never affect it.
- `/metrics` serves Prometheus text (0.0.4), rendered by `observability::PromText` (no extra crate; ADR 0015 unchanged). The app refuses to start when the EVE redirect path equals `/healthz`, `/readyz` or `/metrics`. Bind the listener to loopback; Funnel publishes only the callback path.

### Metrics exposed now
`jobs_queued_total` (jobs started by this process), `jobs_completed_total`, `jobs_failed_total{outcome="retry"|"dead_letter"}`, `jobs_duplicate_total`, `workers_active`, `workers_active_max`. Counters reset at process start.

### Not yet exposed (open, Phase 7)
`job_duration_seconds`, `job_queue_depth`, `esi_requests_total`, `esi_rate_limited_total`, `market_data_age_seconds`, `cache_hits_total`, `alerts_triggered_total`, `notifications_sent_total`, `notifications_failed_total`, `outbox_pending`, `sqlite_write_duration_seconds`, plus the PromQL alert examples and the log-capture tests.
