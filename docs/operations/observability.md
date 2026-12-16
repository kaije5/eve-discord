# Observability

Authoritative source for log fields, metrics, health endpoints and operational alerts.

Status: logging implemented in Phase 1. `/readyz`, `/metrics` and job lifecycle logs implemented in Phase 7 step 1.

Planned work verification, history and private read API are described in the [Phase 9 proposal](../superpowers/specs/2026-12-16-phase-9-monitoring.md). The inventory below describes current behavior.

## Assessment rules (Phase 9, job 9.1)
Implemented as pure functions in `kernel::monitoring`; no sampling, storage or HTTP exists yet. Every rule is evaluated with an injected UTC clock. A limit is exceeded only when the age is strictly greater than it; an age equal to a limit keeps the lower status.

| Stage | Age measured from | Degraded after | Failing after |
|---|---|---|---|
| Collection | Demand start or last complete observation, whichever is later (the oldest unit) | 2 x `MARKET__ORDERS_REFRESH_SECS` (default 600 s) | `MARKET__FRESHNESS_LIMIT_SECS` (default 900 s) |
| Evaluation | When the oldest unit's current inputs, creation, resume or baseline revision first fell due; never reset by a newer snapshot | none | 120 s |
| Delivery | Due time of the oldest unrecorded event, honoring future retry deadlines | none | 300 s |
| Platform work | Due time of the oldest outbox row or job; future schedules and delayed retries excluded | 600 s | none (a required dependency down fails) |

Rules: evidence older than 120 s, missing evidence or evidence whose partition breaks `expected = current + outstanding` is `unknown`, never healthy. No expected work is `idle`. Units waiting for valid inputs are listed as `alert_waiting_inputs` but are not overdue. Overall status priority: failing, unknown, degraded, healthy for active work, idle. A required dependency (SQLite, Redis) that is down fails the platform check even when idle; the gateway is optional and degrades. Reason codes are the fixed snake_case strings of `ReasonCode`.

## Evidence providers (Phase 9, job 9.2)
Providers implement `kernel::StageEvidenceProvider` and read SQLite only; they send no ESI request, Discord message or job. They take the shared sampling cutoff and never read a clock. Nothing calls them yet (sampling arrives in job 9.4).

| Stage | Provider | Units, each counted once | Current when | Outstanding reasons | Age measured from |
|---|---|---|---|---|---|
| Collection | `market_data::MarketMonitor` | Markets with at least one holder | A complete fetch or a `304` (`fetched_at`) is at most two refresh intervals before the cutoff | `market_missing` (no snapshot), `market_stale` | Demand start for a missing market, last confirmation for a stale one |
| Evaluation | `market_alerts::EvaluationMonitor` | Active alerts | The alert's coverage proof matches the market's newest snapshot and, for average alerts, baseline revision | `alert_pending`, `alert_baseline_outdated`, `alert_demand_missing`; `alert_waiting_inputs` (not overdue) | The later of the alert's last status or evaluation write and the availability time of the unmet input (`fetched_at` or baseline `computed_at`) |

Rules and limits:
- Active alerts beyond the holds `DemandAudit::holder_counts("market-alerts:")` reports for their market are `alert_demand_missing`, aged from the alert's last write.
- A missing, stale (older than `MARKET__FRESHNESS_LIMIT_SECS`) or baseline-less input is `alert_waiting_inputs`: the broken prerequisite is reported by collection or by the absent baseline, and the alert is not blamed. A fresh snapshot with no order in the alert's scope is also waiting, never a stall.
- Alert rows evaluated before migration 0015 have no baseline proof. The provider takes an `unproven_since` instant (the composition root passes the process start); such an alert is `alert_baseline_outdated` from that instant at the earliest, until its next evaluation writes proof.
- Limitation: the provider can only see the newest snapshot. If several snapshots pass unevaluated, the age restarts at each new `fetched_at`. The job 9.4 sampler must carry the earliest sample time forward while the same reason stays outstanding, so a newer snapshot cannot reset a backlog. Until then, the outstanding count (not the age) is the reliable stall signal.
- Cost: collection reads are one query over holders joined to subscriptions and snapshots plus one over baselines. Evaluation is one grouped query over the partial index of active alerts. Result size is bounded by markets and proof states, not by alerts. Query plans are asserted in the tests.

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

### Metrics
All names below are served; counters reset at process start. Labels are fixed identifiers only (queue, ESI rate-limit group, outcome); ids, URLs, payloads and error text are never labels (a test scrapes `/metrics` and rejects URLs and secrets).

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `jobs_queued_total` | counter | | Jobs this process started running |
| `jobs_completed_total` | counter | | Jobs that finished successfully |
| `jobs_failed_total` | counter | `outcome` = `retry`, `dead_letter` | Failed attempts by what happened next |
| `jobs_duplicate_total` | counter | | Jobs skipped because they had already succeeded |
| `job_duration_seconds` | histogram | | Handler run time of every attempt (buckets 5 ms to 300 s) |
| `job_queue_depth` | gauge | `queue` | Outstanding jobs per stream |
| `workers_active`, `workers_active_max` | gauge | | Jobs running now, and the peak |
| `esi_requests_total` | counter | `group`, `outcome` = `ok`, `not_modified`, `rate_limited`, `throttled`, `error` | ESI requests; `throttled` means the local budget held the request back |
| `esi_rate_limited_total` | counter | | ESI answers of 429 or 420 |
| `cache_hits_total` | counter | `cache` = `esi_not_modified` | Conditional requests answered `304` |
| `market_data_age_seconds` | gauge | | Age of the stalest order snapshot among markets in demand |
| `market_data_without_snapshot` | gauge | | Markets in demand with no snapshot yet |
| `alerts_triggered_total` | counter | `outcome` = `triggered`, `suppressed` | Crossings recorded by the evaluator |
| `notifications_sent_total` | counter | | Notifications delivered |
| `notifications_failed_total` | counter | `outcome` = `retry`, `terminal` | Failed delivery attempts |
| `outbox_pending` | gauge | | Outbox rows not yet published |
| `sqlite_write_duration_seconds` | histogram | | Time write transactions waited for the write lock (`begin`); the contention signal, not total write time |

A source that fails or exceeds 2 s in a scrape (Redis down, query error) leaves its family without samples for that scrape; `/metrics` still answers 200. `market_data_age_seconds` also has no sample while no market in demand has a snapshot. Writes that bypass `Database::begin` are not in `sqlite_write_duration_seconds`.

### Job logs
Every job emits `job enqueued` (dispatcher) and `job attempt finished` (supervisor) with `job_id`, `correlation_id`, `worker_type`, `queue`, `attempt`, and, on completion, `duration_ms`, `result` (`ok`, `retry`, `permanent_failure`, `attempts_exhausted`) and the error `category`. The handler's error text is never logged.

### Alert examples (PromQL)
Run these in your own Prometheus; none ships with the deployment. Tune thresholds after measuring (step 7).

| Symptom | Expression | First response |
|---|---|---|
| Backlog | `max_over_time(job_queue_depth[10m]) > 500` and not falling | Check `workers_active` against the worker limit and `job_duration_seconds`; look for a slow job type in the logs |
| Stale markets | `market_data_age_seconds > 1800` | Check `esi_requests_total{outcome="rate_limited"}`, then collector job failures; ESI outage means stale data is expected and alerts stay suppressed |
| Rate limits | `increase(esi_rate_limited_total[15m]) > 0` | Confirm one request path per market; lower the market refresh pressure; never bypass the budget |
| Delivery failures | `increase(notifications_failed_total{outcome="terminal"}[1h]) > 0` | Read `result` and `category` in the `job attempt finished` logs; see ADR 0013 for blocked DMs |
| Slow writes | `histogram_quantile(0.95, rate(sqlite_write_duration_seconds_bucket[5m])) > 0.5` | Look for a long transaction or backup; check disk latency |
| Unpublished work | `outbox_pending > 100` for 10 min | `/readyz` for Redis; dispatcher warnings in the logs |
