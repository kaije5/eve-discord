# Observability

Authoritative source for log fields, metrics, health endpoints and operational alerts.

Status: logging implemented in Phase 1. `/readyz`, `/metrics` and job lifecycle logs implemented in Phase 7 step 1.

Work verification, history, the private [read API](monitoring-api.md) and the [runbook](monitoring-runbook.md) are described in the [Phase 9 proposal](../superpowers/specs/2026-12-16-phase-9-monitoring.md). The inventory below describes current behavior.

## Assessment rules (Phase 9, job 9.1)
Implemented as pure functions in `kernel::monitoring`. Every rule is evaluated with an injected UTC clock. A limit is exceeded only when the age is strictly greater than it; an age equal to a limit keeps the lower status.

| Stage | Age measured from | Degraded after | Failing after |
|---|---|---|---|
| Collection | Demand start or last complete observation, whichever is later (the oldest unit) | 2 x `MARKET__ORDERS_REFRESH_SECS` (default 600 s) | `MARKET__FRESHNESS_LIMIT_SECS` (default 900 s) |
| Evaluation | When the oldest unit's current inputs, creation, resume or baseline revision first fell due; never reset by a newer snapshot | none | 120 s |
| Delivery | Due time of the oldest unrecorded event, honoring future retry deadlines | none | 300 s |
| Platform work | Due time of the oldest outbox row or job; future schedules and delayed retries excluded | 600 s | none (a required dependency down fails) |

Rules: evidence older than 120 s, missing evidence or evidence whose partition breaks `expected = current + outstanding` is `unknown`, never healthy. No expected work is `idle`. Units waiting for valid inputs are listed as `alert_waiting_inputs` but are not overdue. Overall status priority: failing, unknown, degraded, healthy for active work, idle. A required dependency (SQLite, Redis) that is down fails the platform check even when idle; the gateway is optional and degrades. Reason codes are the fixed snake_case strings of `ReasonCode`.

## Evidence providers (Phase 9, job 9.2)
Providers implement `kernel::StageEvidenceProvider` and read the database only; they send no ESI request, Discord message or job. They take the shared sampling cutoff and never read a clock. The sampler job (job 9.4, below) calls them once per minute.

| Stage | Provider | Units, each counted once | Current when | Outstanding reasons | Age measured from |
|---|---|---|---|---|---|
| Collection | `market_data::MarketMonitor` | Markets with at least one holder | A complete fetch or a `304` (`fetched_at`) is at most two refresh intervals before the cutoff | `market_missing` (no snapshot), `market_stale` | Demand start for a missing market, last confirmation for a stale one |
| Evaluation | `market_alerts::EvaluationMonitor` | Active alerts | The alert's coverage proof matches the market's newest snapshot and, for average alerts, baseline revision | `alert_pending`, `alert_baseline_outdated`, `alert_demand_missing`; `alert_waiting_inputs` (not overdue) | The later of the alert's last status or evaluation write and the availability time of the unmet input (`fetched_at` or baseline `computed_at`) |

Rules and limits:
- Active alerts beyond the holds `DemandAudit::holder_counts("market-alerts:")` reports for their market are `alert_demand_missing`, aged from the alert's last write.
- A missing, stale (older than `MARKET__FRESHNESS_LIMIT_SECS`) or baseline-less input is `alert_waiting_inputs`: the broken prerequisite is reported by collection or by the absent baseline, and the alert is not blamed. A fresh snapshot with no order in the alert's scope is also waiting, never a stall.
- Alert rows evaluated before migration 0015 have no baseline proof. The provider takes an `unproven_since` instant (the composition root passes the process start); such an alert is `alert_baseline_outdated` from that instant at the earliest, until its next evaluation writes proof.
- Limitation: the provider can only see the newest snapshot. If several snapshots pass unevaluated, its own age restarts at each new `fetched_at`. The provider therefore names each unit of due work (`StageEvidence::due_units`: a hashed identity of market, window, the coverage the alerts hold and the reason) and the sampler carries a unit's earlier due time forward (`kernel::carry_due_since`) only while that same unit is still due and the two samples are at most 150 s apart, so a newer snapshot cannot reset a backlog. Other work in the stage is not proof of the same work: when one alert finishes and another falls due, the new one is measured from its own start. Collection and delivery list no units because they already report the exact age of their oldest due item. Across a longer gap in sampling the earlier age cannot be vouched for and the provider's own age applies.
- Cost: collection reads are one query over holders joined to subscriptions and snapshots plus one over baselines. Evaluation is one grouped query over the partial index of active alerts. Result size is bounded by markets and proof states, not by alerts. Query plans are asserted in the tests.

### Delivery and platform (job 9.3)
`market_alerts::DeliveryMonitor` reads the database only and holds no Discord sink, so sampling cannot send a message (a test asserts it writes nothing). `apps/companion/src/monitoring.rs` composes it with the other providers: `Monitoring::sample(cutoff)` reads every provider concurrently under a 2 s timeout each, and a failed or slow provider leaves its slot empty, which the assessment reports as `unknown` with `evidence_missing`. Adapter error text is never logged, only the stage and error category. `wiring::monitoring` builds it at start-up; the sampler (job 9.4) calls `sample`.

| Delivery unit | Counted as | Reason | Due or stuck from |
|---|---|---|---|
| Eligible crossing (`outcome = triggered`, `delivery = pending`, created in the last 24 h) with no notification row | outstanding | `delivery_row_missing` | event creation |
| Row `pending`, first attempt or retry deadline reached | outstanding | `delivery_overdue` | `next_attempt_at`, else the queue time |
| Row `pending`, retry deadline in the future | outstanding, waiting | `delivery_retry_scheduled` | not overdue |
| Row `sending` for less than 45 s, or `blocking` for less than 45 s | outstanding, waiting | `delivery_in_flight` | not overdue |
| Row `sending` for 45 s or more (the startup recovery rule) | outstanding | `delivery_stuck_sending` | claim time + 45 s |
| Row `blocking` for 45 s or more (account repair not finished) | outstanding | `delivery_blocked_account` | start + 45 s |
| Row `sent`, `failed`, `cancelled`, `suppressed_*` updated in the last 24 h | current | none | |

Outcomes over the trailing 24 h count each event once however many attempts it took, so a retry that finally succeeded is one `sent`:

| Outcome | Source | Effect on status |
|---|---|---|
| `sent` | row `sent` | none |
| `cancelled` | row `cancelled` | none |
| `suppressed` | rows `suppressed_*` and events with a suppressed delivery decision (cooldown, no consent, blocked) | none |
| `rejected` | row `failed` with 50278, 50007, `permission_denied` or `invalid_destination` | none: the recipient's setting is not a Discord outage |
| `failed` | any other `failed` row (timeout, rate limit or temporary failure after the last attempt, unknown, authentication) | `degraded`, reason `delivery_failed` |
| `unconfirmed` | row `failed` with `unconfirmed` | `degraded`, reason `delivery_unconfirmed` |

A failure or unconfirmed warning never masks a `failing` or `unknown` stage. Because the window is 24 h, the warning clears only when the failure leaves the window.

Platform evidence (`PlatformMonitor`, 2 s per probe): PostgreSQL and Redis are required dependencies (a `false` answer fails the platform check even with no work; the database keeps its stable name `sqlite` in the evidence, the API and the `dependency` label, so dashboards and stored history stay continuous); the gateway is optional (down degrades) and comes from `platform_discord::GatewayHealth`, fed by the gateway's shard stage updates, so it says nothing about DM acceptance; a gateway that has not reported yet, or a probe that timed out, is unknown. `oldest_due_since` is `platform_storage::due::oldest_due`: the earliest pending outbox row or enabled schedule at or before the cutoff (future schedules and delayed retries excluded; failed outbox rows excluded). `last_esi_success` is `EsiStats::last_success`, the clock time of the last `200` or `304`.

Limits: job-queue backlog inside Redis (published but unconsumed jobs) is not read; a stalled consumer shows up as lag in the evaluation and delivery stages, not as its own check. Terminal rows are counted by `updated_at`, and a cancellation does not change it, so a row cancelled long after it was queued can fall outside the window. The gateway check assumes a single shard (all known shards must be connected).

## Sampling, history and incidents (Phase 9, job 9.4)
**Go backend (G06.7E).** The Go build runs the same job and writes the same rows and text. The code is `backend/internal/kernel/monitoring` (rules, incidents, due-work identity, wire form), `backend/internal/platform/monitoring` (store, sampler, platform probes, metrics) and one monitor per module (`modules/marketdata/adapters/pgstore/monitor.go`, `modules/marketalerts/adapters/pgstore/monitor.go`), connected only in `backend/internal/app/monitoring.go`. Differences from the reference: the Go build has no Discord gateway, so no gateway dependency is listed unless a test injects one (a dependency that can never report would keep the platform part unknown); the seven-day pruning of buckets and resolved incidents is done by the Go `RunRetention` job (G06.7C), not by the sampler. No monitoring route is mounted without an authorizer, so the API answers 404 in both builds. The text below describes the reference file names; the behavior is the same.

`apps/companion/src/sampler.rs` runs the `SampleMonitoring` job (Maintenance queue, one at a time, 30 s timeout, one attempt) from the persisted schedule `monitoring-sample` every 60 s. It reads every provider at one cutoff, carries backlog ages forward, assesses, and stores the result in one database transaction (`platform_storage::monitoring::record`). It sends no message and makes no upstream request. Failed or slow providers become `unknown` in the assessment; only a storage failure fails the job (the next slot is a fresh sample, so it is not retried).

**Idempotency.** The slot is the schedule's `scheduled_for` from the job's idempotency key (`monitoring-sample@<ms>`). `monitoring_state.last_slot` rejects a slot at or before the last one, so a duplicate delivery, a replay or a restart has one effect and no sample is counted twice. The sample is stamped with the injected clock at run time, not the slot.

**Storage** (migration 0017, aggregates only; no user, workspace, character or alert reference, so [account deletion](../security/data-retention.md#monitoring-history) has nothing to erase):

| Table | Holds |
|---|---|
| `monitoring_state` | One row: last slot, `sampled_at`, overall status, and the newest assessment as JSON with its original timestamps |
| `monitoring_buckets` | One row per 15-minute UTC bucket: `samples` (distinct slots applied), `unknown_samples`, first and last sample time, `max_gap_ms` (longest time between consecutive samples ending in the bucket) |
| `monitoring_bucket_series` | Per bucket and series (`overall`, `collection`, `evaluation`, `delivery`, `platform`): last status, worst status, last expected, current, outstanding, oldest due age, and the trailing-window outcomes as last observed (a gauge, never summed) |
| `monitoring_incidents` | One open row per component and reason (unique index); severity, affected count, opened, updated and resolved times |

**Gaps are explicit.** A bucket with no row is a gap. A bucket that ends a pause carries the pause in `max_gap_ms`. `HistoryBucket::complete()` is true only when samples exist, no gap exceeds 150 s (two and a half intervals, which also absorbs the scheduler's jitter) and the first sample follows the bucket start closely. Downtime therefore never reads as healthy. Event totals are not derived from process counters: outcomes come from durable rows in the delivery provider, stored per bucket as a gauge.

**Incidents.** `kernel::incident_report` derives them from the assessment. One incident per component (`collection`, `evaluation`, `delivery`, `platform`) and reason code, opened when the component is `degraded` or `failing`, updated in place (severity and affected count) and resolved only when the component's evidence is readable and the reason is no longer present. Waiting reasons and evidence codes (`evidence_missing`, `evidence_stale`, `evidence_inconsistent`) never open an incident. An `unknown` component, a timed-out read or a stale whole sample neither opens nor clears anything. New terminal delivery failures and unconfirmed outcomes are `degraded` warnings for as long as they stay in the 24-hour window. Every opened, changed and resolved transition is logged (`monitoring incident`) with `transition`, `component`, `reason`, `severity` and `affected` only.

**Metrics** (added to the inventory below; fixed labels only, read live at each scrape):

| Metric | Labels | Meaning |
|---|---|---|
| `monitoring_sample_age_seconds` | | Age of the newest sample by the live clock. It keeps growing when the scheduler or the job stops. No series before the first sample |
| `monitoring_status` | `component` = `overall`, `collection`, `evaluation`, `delivery`, `platform`; `status` | One series per component and status, 1 for the current one. A sample older than 120 s reports `unknown` for every component |
| `monitoring_oldest_due_age_seconds` | `component` | Age of the oldest overdue unit; absent when nothing is overdue or the sample is stale |
| `monitoring_open_incidents` | `severity` = `degraded`, `failing` | Open incidents. Left out of the scrape when the count cannot be read: absent is not zero |

**Operational responses.**

| Symptom | Likely meaning | First response |
|---|---|---|
| `monitoring_sample_age_seconds` above 120 | The sampler stopped, the scheduler stopped, or the process is down | Check the process and `/readyz`; read `job attempt finished` logs for `SampleMonitoring`; check Redis and the Maintenance queue depth. The age keeps growing, so an alert on it works while the sampler is dead |
| `monitoring_status{component="overall",status="unknown"}` with fresh age | A provider failed or timed out, or evidence is stale | Read the `monitoring evidence unavailable` warnings (stage and error category) |
| `monitoring_open_incidents{severity="failing"} > 0` | A stage has been overdue past its limit | Read the `monitoring incident` log events for the component and reason, then the matching section above |
| Many buckets with `unknown_samples` or long `max_gap_ms` | Repeated provider failures or downtime | Compare with process restarts; gaps are expected across restarts |

**Retention.** Buckets, their series rows and resolved incidents are pruned after seven days by the existing `RunRetention` job (batched, cutoff exclusive: a row exactly at the cutoff stays). Open incidents are kept regardless of age. At the fixed interval the history is at most 673 buckets of five series.

Limits: the sampler reads the previous sample only to carry ages and to compute gaps; after a long pause the first sample cannot prove how long work was overdue before the pause. Incident reasons for a failing stage list every non-waiting reason outstanding in that stage, not only the one that crossed the limit. The account-deletion check is structural (no personal column exists; a test asserts it) rather than an end-to-end deletion.

## Logging
Structured logs use `tracing` through `observability::init_tracing(level, format)`. `format` is `json` (one JSON object per event, for production) or `pretty` (development). `level` is one of `trace`, `debug`, `info`, `warn`, `error`; anything else fails startup with an error naming the value. Logs go to standard error. A second initialization returns `InitError::AlreadyInitialized`; it never panics.

### Required context fields
Every job and worker event carries, as structured fields: `job_id`, `correlation_id`, `worker_type`, `attempt`, `duration_ms` (on completion), `esi_endpoint_category` (for ESI calls) and `result` (classification such as `ok`, `retry`, `permanent_failure`, `rate_limited`). Use spans so the fields attach to every event inside the job. Never use a Discord user ID, character name or alert ID as a metric label; they may appear in logs only where needed for diagnosis.

### Redaction rule
Secrets never reach logs: Discord bot token, EVE client secret, OAuth access and refresh tokens, the encryption key, authorization codes and PKCE verifiers. Hold them in `secrecy` types, whose `Debug` prints `[REDACTED]`, and never format them into messages or fields. Configuration errors name the key, never the value.

## Health and metrics
- `/healthz` is liveness: the process is running and serving HTTP. It checks no dependency.
- `/readyz` is readiness: PostgreSQL answers and its migration history is exactly the one this build ships; Redis answers `PING`. Each probe has a 2 s timeout. Failure returns 503 with `not ready: <names>` (`postgres`, `redis`) and nothing else; recovery returns 200 without a restart. Discord and ESI outages never affect it.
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
| `db_acquire_duration_seconds` | histogram | | Time to check out a connection and begin a transaction (`begin`); the pool-pressure signal, not total write time |
| `db_pool_connections` | gauge | `state` (`idle`, `in_use`) | Pooled connections by state |
| `db_pool_max_connections` | gauge | | Configured pool size |
| `db_transaction_rollbacks_total` | counter | `cause` (`serialization_failure`, `deadlock`, `lock_timeout`) | Transactions rolled back by a concurrent change |
| `db_transaction_retries_total` | counter | | Transactions run again by `retry_transaction` |
| `db_lock_waiting_sessions` | gauge | | Sessions of this database waiting for a lock at scrape time |
| `db_deadlocks_total` | counter | | Deadlocks the server resolved in this database |
| `monitoring_sample_age_seconds`, `monitoring_status`, `monitoring_oldest_due_age_seconds`, `monitoring_open_incidents` | gauge | `component`, `status`, `severity` | Work-verification state; see [Sampling, history and incidents](#sampling-history-and-incidents-phase-9-job-94) |

A source that fails or exceeds 2 s in a scrape (Redis down, query error) leaves its family without samples for that scrape; `/metrics` still answers 200. `market_data_age_seconds` also has no sample while no market in demand has a snapshot. Work that bypasses `Database::begin` is not in `db_acquire_duration_seconds`.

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
| Pool pressure | `histogram_quantile(0.95, rate(db_acquire_duration_seconds_bucket[5m])) > 0.5` | Look for a long transaction or a pool that is too small; compare `db_pool_connections{state="in_use"}` with `db_pool_max_connections` |
| Lock contention | `db_lock_waiting_sessions > 0` for several minutes, or `rate(db_deadlocks_total[5m]) > 0` | Find the blocking transaction in `pg_stat_activity`; a deadlock means two code paths lock rows in different orders |
| Unpublished work | `outbox_pending > 100` for 10 min | `/readyz` for Redis; dispatcher warnings in the logs |
