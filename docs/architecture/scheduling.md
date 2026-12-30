# Scheduling

Authoritative source for how recurring and one-shot jobs are scheduled and recovered.

Status: the generic scheduler is implemented in Phase 2; market demand-driven scheduling in Phase 4; demand by idempotent holders in Phase 5.

## Design
Due times live in the SQLite table `scheduled_jobs`, not in Redis ([ADR 0017](../adr/0017-scheduling-in-sqlite-and-shared-migrations.md)). Each tick (`SCHEDULER_INTERVAL_SECS`) of `platform_jobs::Scheduler`:
1. reads due, enabled rows (at most 100);
2. skips rows whose queue already holds `WORKERS__BACKPRESSURE_LIMIT` or more outstanding entries (the row stays due);
3. in **one SQLite transaction**, writes an outbox row per admitted schedule and advances `next_run_at` (one-shot rows are removed).

The outbox dispatcher then publishes the rows to Redis ([worker architecture](worker-architecture.md)). Redis is never read inside the SQLite transaction.

## Idempotency
The job idempotency key is `{schedule_key}@{next_run_at}`. Re-arming the same slot after a rollback or restart produces the same key, and the outbox keeps one row per queue and key.

## Missed runs and jitter
After downtime a recurring schedule emits one job, then moves to the first slot after now. It never replays the missed runs. The next slot gains up to 10% of the interval in jitter.

## Recovery
- Redis restart or data loss: the schedule is intact in SQLite. Published outbox rows whose job never succeeded are republished at startup (see [Redis](redis.md)).
- Process restart: the scheduler resumes from `next_run_at`.

## Grant schedules (P02)
Each connected grant owns one schedule per sync source, keyed `grants-sync:{grant_id}:{source}`, written in the same transaction as the grant. The job carries the grant generation: a job from before a reconnect finds a newer generation and ends without work. A source that reports a cache expiry longer than its interval defers its own schedule. Disconnect, character removal and a rejected token delete or stop the schedules. The recurring `grants-rotate-keys` job (hourly, Maintenance queue, one at a time) re-seals credentials after a key rotation and retries owed purges (in Go: G06.7B, `backend/internal/modules/grants/application/maintenance.go`; the schedule is created at every start with grants on, and with grants off only while a purge is owed) ([secrets management](../security/secrets-management.md#key-rotation)) and retries owed purges. Job outcomes that depend on a grant (a rejected token, a purge after a finished run) apply only while the job's generation is still the grant's current one. With grants off none of these rows exist. The Go backend writes these rows in `grants/adapters/pgstore` from a plan the composition root builds out of the registered sources (G05 wave A: the finance wallet, 30 minutes, due at consent); it replaces them on a re-consent and deletes them on disconnect, character removal and workspace erasure, all in the transaction that changes the grant.

## Polling scale (Phase 4)
Market collection cost and capacity (about 1,900 one-page markets at a 5-minute refresh) are calculated in [market data](market-data.md). Demand holders add and remove `market-orders:*` and `market-history:*` schedules ([ADR 0021](../adr/0021-idempotent-market-demand-holders.md)). At startup the alert holders are reconciled first, then `SubscriptionService::reconcile` rebuilds the schedules from SQLite.
