# ADR 0003: Cargo workspace boundaries and module-per-use-case

## Status
Accepted and implemented. Phase 8 review: no module depends on another module (`modules/*/Cargo.toml`); cross-module calls go through `kernel` ports. Carried into Go packages by [ADR 0040](0040-go-backend-migration.md).

## Context
The owner wants a module per use case so new use cases are added without changing the core (design section 4 and 5).

## Decision
Shared crates: `kernel`, `platform-storage`, `platform-jobs`, `platform-discord`, `platform-eve`, `observability`. Use cases live in `modules/*` (`accounts`, `market-alerts`). Modules depend on `kernel` and platform crates, never on each other, and register commands, jobs, events, schedules and migrations through `kernel::Module`. `apps/companion` is the only place modules are listed.

## Alternatives
One crate with feature-gated folders (boundaries by convention only); runtime plugins (no stable Rust ABI, excluded by the no-microservices rule).

## Trade-offs
More crates than a flat layout, and a kernel that must stay small and stable.

## Consequences
The compiler enforces that modules do not reach into each other. Phase 1 creates only `apps/companion` and `observability`; the others arrive with the phase that needs them.

## Reconsider when
The kernel grows into a dumping ground, or two modules need shared domain types that belong in neither.
