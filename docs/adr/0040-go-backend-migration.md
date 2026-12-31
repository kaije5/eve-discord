# ADR 0040: Go backend migration beside the L02 Rust reference

## Status
Proposed 2026-12-28. The owner selected a same-repository migration after L02 on 2026-12-28. Amends [ADR 0001](0001-rust-and-tokio.md) for the replacement backend only. Carries [ADR 0003](0003-workspace-boundaries.md) and [ADR 0033](0033-postgresql-and-checked-sql.md) into Go. Cutover done 2026-12-31 (G07); the Rust backend's retirement is [ADR 0045](0045-retire-the-rust-backend.md). Plan: [Go migration](../superpowers/plans/2026-12-28-go-migration.md). Interfaces: [Go interfaces](../superpowers/specs/2026-12-28-go-interfaces.md).

## Context
Repeated compilation across worktrees is costly. Reuse improved a Rust check in an experiment, but full iteration and parallel throughput remain unproven. The owner prioritises reusable interfaces and exact ISK ahead of additional features. Users may sign in again, and pending execution attempts need no continuity.

## Decision
- Develop one Go modular monolith in `backend/` beside the Rust implementation. Rust at the L02 commit is the behavioral reference and the sole production backend until a single-writer cutover.
- Amend ADR 0001: the "no Go runtime" rule no longer applies to `backend/`. Rust rules apply to the existing backend, Go rules to the replacement, PostgreSQL rules to both.
- Carry ADR 0003 module boundaries into checked Go packages: modules depend on `kernel` and platform packages, never on each other. A CI import check enforces this.
- Preserve ADR 0033 guarantees (one migration history, immutable applied SQL, checked SQL) with equivalent Go validation.
- Freeze features on both implementations. Security fixes, correctness fixes and release blockers stay eligible, each with a shared regression case.
- Permit fresh authorisation and fresh job scheduling under the disposition rules in the plan. Keep the web application, PostgreSQL schema lineage, Redis Streams and one process topology.
- No runtime bridge between languages. No permanent hybrid.
- Money is integer hundredths of ISK. Floating point is forbidden for money.

## Alternatives
- **Optimise Rust only.** Cheaper and the benchmark control, but leaves worktree contention and the existing implementation model.
- **Separate repository.** Isolates builds but splits changes to SQL, fixtures and web contracts.
- **Permanent hybrid.** Gradual deployment, but two runtimes own private data and delivery.
- **Replace Rust in place.** Removes the working reference and complicates rollback.

## Trade-offs
Two build pipelines and duplicated implementation work are temporary costs. Go needs explicit checks for races, missing state cases, overflow and package boundaries. Faster builds are an objective to measure, not an assumption.

## Consequences
One schema lineage and one active production backend. Contract evidence is maintained throughout both builds. Users must reconnect and old pending notifications may never arrive; publish those effects before the switch. `AGENTS.md`, stack, build, architecture, testing and release guidance are updated in G00 to scope rules per backend. L03 stays closed until G08 passes. *Update 2026-12-31: the owner marked G08 completed and opened L03 with follow-ups open; see [project status](../project-status.md#g08-completed-by-owner-decision-2026-12-31).*

## Reconsider when
Measured iteration gains disappear, deployment requires permanent dual writers, the target load cannot be sustained, or behavior, privacy, ISK or recovery guarantees cannot be matched.
