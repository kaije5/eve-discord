# ADR 0011: Worker concurrency

## Status
Accepted, implemented in Phase 2

## Context
Collection, evaluation and delivery must stay responsive without unbounded task creation (master prompt 4.3, 11).

## Decision
Long-running services are the scheduler, queue consumers and dispatcher. Workers are spawned per job, bounded by global and per-worker-type semaphores, with a timeout and a lease where needed. There is never a task per user or per alert.

## Alternatives
A permanent task per alert (does not scale, wastes memory); unbounded spawn per message (overload).

## Trade-offs
Backpressure delays jobs under load instead of failing them.

## Consequences
Limits are configuration (`workers.*`) and exposed as metrics.

## Reconsider when
Measured queue latency in Phase 7 shows a different model is needed.

Phase 7 measurement: at the target population the pipeline delivered about 11 notifications per second with 8 workers against an instant sink, which does not show a need for a different model (`docs/development/testing.md#capacity-and-recovery-measurements`).
