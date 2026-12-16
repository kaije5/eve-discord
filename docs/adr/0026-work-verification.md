# ADR 0026 — Verify application work inside the existing service

## Status
Accepted for post-MVP Phase 9 (job 9.1, 2026-12-16). Extends [ADR 0015](0015-observability.md). No deployment change yet.

### Disposition (job 9.1)
Reviewed against the architecture boundaries. Evidence types, fixed reason codes, provider ports and the pure assessment rules live in `kernel` (`crates/kernel/src/monitoring.rs`), which already hosts the clock and ports and knows no Discord, Redis or SQLite type. Modules implement providers in later jobs and never depend on each other. No change to the decision was needed.

## Context
Readiness can stay green while an evaluator stops. Trigger counts cannot distinguish quiet markets from missed evaluations. The future frontend needs private, structured evidence without a second monitoring stack.

## Decision
Each module supplies bounded evidence of expected and completed work through kernel ports. The composition root combines reports with platform signals once per minute using the existing scheduler. Keep a last successful sample with its timestamp, aggregate history and incident transitions in SQLite. Serve the same assessment to a separately mounted, administrator-only JSON router. Keep collection independent of HTTP requests and of frontend availability. See the [Phase 9 specification](../superpowers/specs/2026-12-16-phase-9-monitoring.md).

## Alternatives
- Scrape existing counters alone. Restarts lose totals and a busy market can hide a stalled one.
- Deploy Prometheus and Grafana. Useful for fleet operations, with additional services and a separate interface to maintain.
- Recompute on every page request. Cost grows with readers and gaps while nobody visits are invisible.

## Trade-offs
Sampling bounds load but adds detection latency. Durable aggregates cost writes. A monitor sharing the application or its scheduler cannot independently detect a host outage. Consumers must check sample age.

## Consequences
Preserve the existing probes, callback isolation and deployment. Use new SQLx migrations and bounded retention. No user-level history in monitoring. Keep the router unmounted in production until real admin authorization is wired. External paging and live synthetic DMs require separate operational decisions.

## Reconsider when
Multiple hosts, independent uptime guarantees, longer retention or measured overhead justify a different collection or storage model.
