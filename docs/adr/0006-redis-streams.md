# ADR 0006: Redis Streams for durable job transport

## Status
Accepted, implemented in Phase 2

## Context
Jobs must survive consumer crashes and be reclaimable (master prompt 13).

## Decision
Per-queue streams with consumer groups, acknowledgements after durable processing, pending-entry reclamation, delayed retries from a sorted set, bounded stream length and a dead-letter stream. Redis Pub/Sub is never used for critical jobs.

## Alternatives
Redis lists (no per-consumer pending tracking); Pub/Sub (loses messages).

## Trade-offs
Delivery is at-least-once, so every consumer must be idempotent.

## Consequences
Job envelope carries an idempotency key and attempt count. Retry backoff uses a scheduled set, not sleeping tasks.

## Reconsider when
A broker with stronger semantics is needed, or stream memory use becomes a problem.
