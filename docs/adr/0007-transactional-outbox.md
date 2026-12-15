# ADR 0007: Transactional outbox

## Status
Accepted, implemented in Phase 2

## Context
SQLite and Redis cannot commit atomically, yet results and follow-up jobs must not diverge (master prompt 15).

## Decision
Producers write the result and an outbox row in one SQLite transaction. A dispatcher publishes outbox rows to Redis, then marks them published. A crash between publish and mark causes a duplicate publish, which consumers tolerate through idempotency keys.

## Alternatives
Publish to Redis inside the transaction (can lose or duplicate on crash); two-phase commit (not available).

## Trade-offs
Extra table and dispatcher; added latency for follow-up jobs.

## Consequences
Duplicates are expected and handled; no claim of atomicity across Redis and SQLite.

## Reconsider when
A single-store design removes the need to cross two systems.
