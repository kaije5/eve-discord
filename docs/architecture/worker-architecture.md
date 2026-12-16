# Worker architecture

Authoritative source for worker lifecycle, concurrency limits, retries and supervision.

Status: implemented in Phase 2 (`crates/platform-jobs`). Module handlers: market data (Phase 4), alert evaluation (Phase 5, concurrency 4 per job type, timeout 60 s; see [alert engine](alert-engine.md)).

## Services and workers
Long-running services: the **supervisor** (reads queues, reclaims abandoned messages, promotes due retries), the **dispatcher** (publishes outbox rows to Redis) and the **scheduler** (turns due schedules into outbox rows). Workers are short-lived: the supervisor spawns **one task per delivery**, never one per user or alert.

A worker handles a delivery in this order: decode, find the handler, check the schema, skip when the idempotency key already succeeded, check the redelivery limit, take the lease (the per-type permit is taken before the task starts, and a delivery whose type is full waits without holding a global slot) `job:{idempotency_key}`, run the handler under its timeout (renewing the lease), record the result, acknowledge, release the lease. See [ADR 0011](../adr/0011-worker-concurrency.md).

## Typed jobs
A job is a `kernel::Job` (type name, schema version range, queue) carried in a `JobEnvelope` (job id, type, schema version, timestamps, attempt, correlation id, idempotency key, payload). Handlers are registered by modules through `kernel::register`. Newer envelope fields are ignored by older consumers; a `schema_version` outside the handler's range is dead-lettered.

## Limits
| Limit | Source |
|---|---|
| Jobs running at once, all types | `WORKERS__GLOBAL_CONCURRENCY` (permits are taken before more messages are read) |
| Jobs of one type | `WorkerOptions.concurrency` |
| Timeout | `WorkerOptions.timeout`, else `WORKERS__EXECUTION_TIMEOUT_SECS` |
| Attempts | `WorkerOptions.max_attempts`, else `WORKERS__MAX_ATTEMPTS` |
| Outstanding entries per stream | `WORKERS__BACKPRESSURE_LIMIT` (scheduler and dispatcher hold back) |

## Retry classification
`kernel::ErrorCategory::retry_class` decides: `TransientInfra` and `StaleData` retry; `RateLimited` retries after the hinted delay (capped); everything else is permanent. A timeout counts as `TransientInfra`. Delays are `base * 2^(attempt-1)` capped at `RETRY_MAX_SECS`, scaled by 0.5 to 1.0 jitter, and wait in the Redis sorted set `jobs:delayed`, never in a sleeping task.

## Dead letters
A message is copied to `jobs:dead-letter` with a reason and acknowledged in one Lua script: if the copy fails, the message stays pending. Reasons: `invalid_envelope`, `unknown_job_type`, `unsupported_schema`, `redelivery_limit` (more than twice the maximum attempts of redeliveries, which catches a crash loop), `permanent_failure`, `attempts_exhausted`. Each dead letter is logged at error level with job id, type, correlation id and category, never the payload.

## Supervision and failure
- A handler runs in its own task. A panic is logged at error level and handled as a permanent failure (dead-lettered). A timeout or lost lease aborts the task and waits until it has stopped before the retry is scheduled; synchronous code stops only when it returns. Shutdown aborts the task.
- The lease is renewed beside the handler. When Redis reports the lease gone, the handler task is aborted and the attempt ends as a transient failure; the retry is idempotent by key. A write a handler already sent cannot be recalled, so handlers still need their own idempotency (the key is in `JobContext`).
- Redeliveries that Redis counts while an entry only waits for a job slot in this process are subtracted from its delivery count; only real attempts count toward the redelivery limit.
- A failed lease release is logged and never hides the job's outcome; the lease expires on its own.
- A worker that dies leaves its message pending; after `WORKERS__RECLAIM_IDLE_SECS` another consumer takes it over.
- Two deliveries of one idempotency key never run together (lease) and never run after a success (unique `succeeded` row in `job_executions`).
- Redis errors never end a service: it logs once per outage and keeps polling.
- Shutdown stops intake, waits for running jobs up to the grace period, then aborts them; their messages stay pending and are reclaimed after restart.
- Metrics are in-process counters (`JobMetrics`); Prometheus export is Phase 7.

## Module jobs
| Job | Queue | Module | Notes |
|---|---|---|---|
| `SyncStaticData` | `jobs:static-data` | market-data | Concurrency 1, timeout 300 s. Downloads the SDE only when the release fingerprint changed; transient failures retry, malformed data is permanent. Scheduled by the app (`sde-sync`). |

## Recovery after a Redis loss
Redis may lose its data; SQLite is the record. The durable states a job passes through are the outbox row (`pending`, `published`) and the execution rows (`running`, `retry` with `retry_at`, `succeeded`, `dead_lettered`, `failed`). After a loss the dispatcher republishes every published job that is not final, keeping attempt numbers and retry deadlines, and never republishes a succeeded or dead-lettered job. The rule and its table are in [Redis](redis.md#recovery-after-a-redis-loss).
