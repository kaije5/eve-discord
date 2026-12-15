# ADR 0024 — Keep compact job completion keys

## Status
Accepted and implemented in Phase 7. Extends ADR 0014.

## Context
A worker can commit success and stop before acknowledging Redis. A pending message may survive any configured detail retention period, including through AOF restarts.

## Decision
Migration 0010 preserves each deleted success key in a SQLite primary-key table through a transaction-local delete trigger. The supervisor's existing success checks read live and archived keys in one statement. Retain archived keys indefinitely.

## Alternatives
Keeping full execution rows preserves unnecessary detail. A time limit cannot prove that all stream copies and delayed retries have disappeared. Checking Redis before deletion would introduce a race between stores.

## Trade-offs
One key per distinct successful job grows with lifetime throughput. The table stores no payload, error or attempt history. Indexing all execution statuses adds write and disk cost.

## Consequences
Backups include the guards. Monitor database and backup size separately from the retention window. Keys already deleted before upgrade cannot be reconstructed from missing records.

## Reconsider when
A durable protocol can prove that every copy of a job is retired, or measured storage pressure justifies a more compact representation.
