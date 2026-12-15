# ADR 0005: Redis for cache, queues, leases and temporary state

## Status
Accepted, implemented in Phase 2

## Context
Workers need a shared queue, leases, scheduling coordination and short-lived OAuth state (master prompt 4.4, 13).

## Decision
Redis holds caches, job streams, due-job sorted sets, leases and temporary authentication state with explicit TTLs and namespaced keys. Nothing critical exists only in Redis. AOF is enabled in production.

## Alternatives
SQLite-only job table (no extra service, but polling and lock contention); RabbitMQ or Kafka (more infrastructure, excluded).

## Trade-offs
A second stateful service to operate. Loss of Redis loses in-flight work and caches.

## Consequences
Recovery rebuilds scheduling state from SQLite and the outbox (documented in `docs/architecture/redis.md`).

## Reconsider when
Job volume or durability needs exceed what Redis AOF on one host provides.
