# ADR 0002: Modular monolith

## Status
Accepted and implemented in Phase 1 (one Cargo workspace, `apps/companion` as composition root); confirmed by the Phase 8 architecture review.

## Context
The target is 1,000 users and 10,000 alerts on one host. Microservices would add deployment and failure modes with no benefit (master prompt 4.2, 4.6).

## Decision
One deployable process containing the Discord transport, HTTP server, scheduler, queue consumers, workers and outbox dispatcher, separated by crate boundaries and interfaces.

## Alternatives
Separate services per worker group (independent scaling, but network and operational cost); one flat crate (simplest, but boundaries erode).

## Trade-offs
A single process shares fate: a crash restarts everything. Mitigated by at-least-once jobs and persisted state.

## Consequences
Worker groups can be extracted into processes later because they communicate only through Redis Streams and SQLite.

## Reconsider when
A worker group needs different scaling, resource limits or failure isolation than the rest of the process.
