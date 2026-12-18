# ADR 0033 — PostgreSQL and compile-time SQL checks

## Status
Accepted for the [post-P05 milestone](../product/expansion-roadmap.md). Supersedes
[ADR 0004](0004-sqlite-source-of-truth.md) at cutover and amends the storage
portion of [ADR 0016](0016-deployment-topology.md). SQLite remains authoritative
until the migration has passed verification.

## Context
The SQLite market drill met its target. It did not exercise concurrent stock
reservations, contracts and transport. The owner selected PostgreSQL before P06
so these modules and future work share one schema and query validation process.

## Decision
Use PostgreSQL via SQLx with a single migration history for the new engine.
Preserve the applied SQLite history for source verification and rollback.
Keep integer hundredths and UTC epoch timestamps. Compile eligible literal SQL
against the migrated database and check offline metadata in CI. Exercise dynamic
statements in integration tests. Keep database types inside adapters.

Protect read-modify-write operations explicitly. Lock a stable parent before
reading dependent rows, including when a reservation does not yet exist.
Use consistent lock order, conditional updates and unique idempotency keys.
Keep the outbox in the same transaction. Retry only complete, replay-safe
transactions on serialization failure or deadlock. Never repeat external effects.

## Alternatives
SQLite with checked queries costs less to operate and retains a single writer.
Diesel adds a repository rewrite. Supporting both engines permanently doubles
the concurrency and migration test matrix.

## Trade-offs
PostgreSQL permits independent writes but requires a private service, secret
management, connection limits, backups and contention monitoring. No throughput
improvement is assumed.

## Consequences
Run automated regressions on both engines. Stop writers and workers, take and verify
a consistent SQLite backup, then import into an empty PostgreSQL database.
Preserve IDs, encrypted grants and completion guards, advance identity sequences
past historical high-water marks and compare rows and ownership before enabling
writes. Test restore and Redis reconstruction. Before reopening writes, rollback
uses the previous binary and frozen SQLite backup. After reopening, stop writes
and reconcile subsequent changes before reverting. Never silently discard them.

## Reconsider when
Measured contention, recovery time or host resource costs exceed deployment
targets, or the deployment topology changes.
