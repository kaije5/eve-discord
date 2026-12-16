# ADR 0014: Database retention

## Status
Accepted. Implemented in Phase 7 step 3 (ten-minute `RunRetention` job). Account deletion implemented in Phase 8 ([ADR 0025](0025-account-deletion-across-modules.md)).

## Context
Storage must stay predictable without breaking idempotency (master prompt 14).

## Decision
Configurable defaults: market snapshots 30 days, daily history 365 days, job executions 14 days, alert and notification events 90 days, active user configuration until removed. Full order books are not stored. Cleanup deletes in bounded batches and never removes records needed for idempotency.

## Alternatives
Keep everything (unbounded growth); store full order books (large, no requirement).

## Trade-offs
Older observations are unavailable for debugging.

## Consequences
The `RunRetention` job applies the policy; growth was measured once in Phase 7 (about 140 MB per simulated day at 1,000 markets, dominated by finished jobs; about 2 GB at the default 14-day job retention; see `docs/development/testing.md#capacity-and-recovery-measurements`). This estimate excludes permanent completion keys ([ADR 0024](0024-durable-completion-guards.md)). A job's outbox row and execution rows are removed together and only once final, so the Redis recovery rule stays sound.

## Reconsider when
A feature needs longer history.
