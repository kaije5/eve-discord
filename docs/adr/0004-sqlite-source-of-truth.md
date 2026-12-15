# ADR 0004: SQLite as the source of truth

## Status
Accepted, implemented in Phase 2

## Context
A single-host deployment with modest write volume needs a durable store that is simple to back up (master prompt 4.4, 14).

## Decision
SQLite via SQLx is authoritative for users, alerts, market data, durable events and outbox. WAL mode, foreign keys and a busy timeout are enabled; transactions are short and never span network calls. Redis state must be reconstructable from SQLite.

## Alternatives
PostgreSQL (better write concurrency, but another service and out of MVP scope); Redis as primary (loses durability guarantees).

## Trade-offs
A single writer limits write throughput. Backups must account for WAL.

## Consequences
Operations stay to one file plus Redis. Migrations are SQLx. The file must live on local storage, never a shared network filesystem.

## Reconsider when
Multiple hosts must write concurrently, or write contention measured in Phase 7 exceeds targets. PostgreSQL migration is then a new ADR.

Phase 7 measurement: the target population (1,000 users, 10,000 alerts, 1,000 markets) ran on one SQLite file with no write-contention failure; the file reached 500 MB and backed up online in 6.7 s (`docs/development/testing.md#capacity-and-recovery-measurements`). The measurement used a mocked ESI and does not exclude contention under real latency.
