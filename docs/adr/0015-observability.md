# ADR 0015: Observability

## Status
Accepted. Logging and `/healthz` in Phase 1; `/readyz`, `/metrics` in Phase 7 step 1

## Context
A long-running service needs diagnosable behavior and operational signals (master prompt 22).

## Decision
`tracing` structured logs (JSON in production) with correlation context and secret redaction; Prometheus-compatible metrics with low-cardinality labels; `/healthz` (liveness, no dependency checks), `/readyz` and `/metrics` in Phase 7. A temporary upstream outage never restarts the process.

## Alternatives
Unstructured logs; a full monitoring stack in the default deployment (not required).

## Trade-offs
No dashboards out of the box; alert rules are documented instead.

## Consequences
Phase 1 delivers logging and `/healthz`; metrics and readiness follow in Phase 7.

## Reconsider when
Operating scale needs tracing across processes or hosted monitoring.
