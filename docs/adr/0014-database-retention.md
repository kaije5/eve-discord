# ADR 0014: Database retention

## Status
Accepted. Implemented in Phase 7 step 3 (hourly `RunRetention` job). Full account deletion remains open (see data retention).

## Context
Storage must stay predictable without breaking idempotency (master prompt 14).

## Decision
Configurable defaults: market snapshots 30 days, daily history 365 days, job executions 14 days, alert and notification events 90 days, active user configuration until removed. Full order books are not stored. Cleanup deletes in bounded batches and never removes records needed for idempotency.

## Alternatives
Keep everything (unbounded growth); store full order books (large, no requirement).

## Trade-offs
Older observations are unavailable for debugging.

## Consequences
The `RunRetention` job applies the policy; growth is measured in Phase 7 step 7. A job's outbox row and execution rows are removed together and only once final, so the Redis recovery rule stays sound.

## Reconsider when
A feature needs longer history.
