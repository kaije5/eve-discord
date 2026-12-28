# ADR 0001: Rust and Tokio

## Status
Accepted, implemented in Phase 1. Amended by [ADR 0040](0040-go-backend-migration.md): the replacement backend in `backend/` is Go; this decision governs the Rust backend until its retirement.

## Context
The owner requires a reliable, observable, long-running service with no second backend runtime (master prompt 4.1). Many concurrent I/O tasks, bounded concurrency and graceful shutdown are needed.

## Decision
All application logic is Rust on stable, pinned in `rust-toolchain.toml` (1.99.1), using Tokio for async execution. Shell, SQL, config and CI definitions are allowed; no Node.js, Python or Go runtime.

## Alternatives
Go (simple concurrency, but excluded by the owner); Python or Node (fast to write, weaker guarantees for money handling and long-running workers); async-std or smol (smaller ecosystem for Axum, Serenity and SQLx).

## Trade-offs
Longer compile times and a steeper learning curve, in exchange for type safety, exact decimal handling and one runtime for every component.

## Consequences
All crates use Tokio. MSRV follows the highest dependency MSRV (SQLx 0.9 needs 1.94). Blocking work must use `spawn_blocking`.

## Reconsider when
The service needs a runtime other than Tokio, or a required dependency drops Rust support.
