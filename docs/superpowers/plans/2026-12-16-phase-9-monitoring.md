# Phase 9 — Monitoring implementation jobs

Planned 2026-12-16. No implementation or test results claimed. Read [AGENTS.md](../../../AGENTS.md), the [specification](../specs/2026-12-16-phase-9-monitoring.md) and [ADR 0026](../../adr/0026-work-verification.md) first. Use the existing [observability inventory](../../operations/observability.md) as the baseline.

## Run instructions

Use this prompt with the job number substituted. Start each job from the integrated results of its prerequisites.

> Implement only job 9.1 in docs/superpowers/plans/2026-12-16-phase-9-monitoring.md. Follow its shared instructions and acceptance checks. Stop after verifying and documenting that job. Leave frontend design and implementation untouched.

For every job, demonstrate a failing test first, implement the smallest change, rerun it, then run the repository checks in AGENTS.md. Use an injected clock, isolated SQLite and Redis where needed, mocked upstreams and no real messages. Review the diff against the spec and security constraints. Update authoritative docs, [project status](../../project-status.md) and the checkbox with actual evidence and unrun checks. Preserve Phase 8 release status. No UI, external service, production credentials or deployment changes.

## Jobs

### 9.1 — Evidence types and assessment rules
- [x] Done 2026-12-16 (evidence in [project status](../../project-status.md)). Start here. Review ADR 0026 against current boundaries and record its disposition. Define typed aggregate reports and provider ports in `crates/kernel`, with pure assessment logic and fixed reason codes. Reuse existing clock and configuration. Document defaults and the outcome timestamp used for each measure.
- Prove idle versus unknown, quiet but current, mixed severity, exact cutoff boundaries, missing evidence and partition invariants. Test monotonic overdue age while inputs change. No storage or HTTP required.

### 9.2 — Market and evaluation coverage
- [x] Done 2026-12-16 (evidence in [project status](../../project-status.md)). Requires 9.1. Implement batched evidence in `modules/market-data` and `modules/market-alerts` through kernel ports. Compare active demand with actual holds. Inspect evaluator writes and baseline revisions. Add any missing durable evidence in a new migration and commit it atomically with successful evaluation. Handle existing rows without inventing proof.
- Prove two alerts share collection, one stalled alert is visible among healthy ones, baseline-only changes invalidate coverage and a newer snapshot cannot hide a stall. Cover initial demand, resume, missing side, missing history, stale and partial data, duplicate jobs, pause and deletion. Check query plans and unchanged ESI request counts.

### 9.3 — Delivery and platform evidence
- [x] Done 2026-12-16 (evidence in [project status](../../project-status.md)). Requires 9.1. Implement aggregate delivery reads in the market-alerts SQLite adapter. Collect queue, outbox, dependency and gateway evidence through owning platform crates. Wire providers in `apps/companion`. Preserve existing retry and readiness behavior.
- Prove detection of a missing delivery row, overdue attempt, stuck claim and blocked account repair. Test a future retry, suppression, cancellation, permanent rejection, unconfirmed outcome, successful retry counted once, Redis loss and gateway disconnect. Verify sampling cannot send a DM.

### 9.4 — Sampling, history and incidents
- [x] Done 2026-12-18 (evidence in [project status](../../project-status.md)). Requires 9.2 and 9.3. Add platform storage migrations and repositories, schedule the bounded sample job, persist assessments and incident transitions, add retention and export fixed-label metrics including sample age. Document schema, operational responses and retention. Keep live sample age observable if the scheduler stops.
- Replay a slot twice and across restart. Verify one effect, no double counts, gaps across downtime, partial reads, stale samples, incident escalation and recovery, UTC rollover, seven-day pruning and account deletion. Confirm historical gaps do not appear healthy. Verify private data stays out of metrics, history and logs.

### 9.5 — Private read API
- [x] Done 2026-12-18 (evidence in [project status](../../project-status.md)). Requires 9.4. Build the six specified Axum routes in `apps/companion` behind a required administrator authorization boundary. Document versioned response schemas, examples and error codes in the operations docs. Keep production mounting disabled until real authorization exists. Preserve callback path isolation including configuration collisions.
- Exercise every route with authorized, unauthenticated and denied test callers. Check production route absence, stale and empty reports, storage errors, bounded ranges, cursor validation, redaction and no-store headers. Assert reads never schedule work or call upstreams.

### 9.6 — Failure drills and overhead verification
- [ ] Requires 9.5. Extend the existing end-to-end harness and [capacity measurements](../../development/testing.md). Compare identical workloads with and without sampling. Record steady-state RSS delta, sample duration, SQLite write contention, database growth, delivery latency and upstream request counts. Investigate missed targets and document remaining limitations.
- Demonstrate a quiet healthy market, halted evaluation with readiness still green, delayed delivery, stopped sampler, restart and recovery. Verify incident deduplication and accurate history through each drill. Run the full repository checks, review actual output, and publish the operational runbook and remaining integration prerequisites.

## Follow-up outside Phase 9
Frontend discovery and administrator identity integration are separate work. Make the future page consume the documented contract. Decide separately whether independent uptime checks or a live delivery canary are warranted.
