# ADR 0017: Schedules in SQLite, one shared migration history

## Status
Accepted, implemented in Phase 2

## Context
Phase 2 builds the job system. Master prompt 12 asks for Redis sorted sets "or an equivalent justified mechanism" for due jobs, and requires scheduling state to be rebuildable from SQLite after Redis loss. The design (section 6) fixes one shared SQLx migration history but leaves open how modules contribute migrations.

## Decision
- Due times and recurrence live in the SQLite table `scheduled_jobs`. Each scheduler tick writes outbox rows and advances `next_run_at` in one SQLite transaction. The outbox dispatcher then publishes to Redis. The Redis sorted set `jobs:delayed` holds only retries waiting for their backoff, and the `market:schedule` key from master prompt 13 is not created.
- Migrations live in one directory, `migrations/`, embedded by `platform-storage`. Platform tables are unprefixed; module tables carry the module name. The `kernel::Module` trait has no migration hook yet; the phase that adds the first module table adds it (or keeps the shared directory).
- Redis operations that must be atomic (promoting due retries, lease renew and release) are Lua scripts.
- Timestamps in SQLite are UTC unix milliseconds in `INTEGER` columns.
- A Redis epoch marker lets the dispatcher detect Redis data loss at startup and republish outbox rows whose job never succeeded.

## Alternatives
- Redis sorted set as the primary schedule, with SQLite as a backup: needs a second rebuild path and risks a schedule that exists only in Redis.
- One migration directory per module: more moving parts for a single-database deployment, with no isolation gain because all tables share one file.
- RFC 3339 text timestamps: easier to read, slower to compare, and a second parsing path.

## Trade-offs
Scheduling latency includes the outbox poll interval (default 500 ms). The scheduler and dispatcher each assume one running instance. Lua scripts make Redis behavior harder to read than plain commands.

## Consequences
Redis loss costs in-flight work and caches, never the schedule. Schedules created by Phase 4 (market collection) use `scheduled_jobs` upserts. Retry and lease logic is tested against a real Redis.

## Reconsider when
Several scheduler instances must run (needs a lease on the scheduler), or measured outbox latency misses a market-data freshness target.
