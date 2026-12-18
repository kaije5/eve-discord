# AGENTS.md

Persistent instructions for coding agents working on EVE Companion. Read this file first, then the documents it points to.

## Project purpose
EVE Companion is a personal Discord application that links a player's EVE Online character and sends private notifications. The MVP delivers market price alerts. It is a platform: later use cases are added as separate modules. Source specification: `docs/product/master-prompt.md`. Approved design: `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md`. Status: `docs/project-status.md`. Web frontend: visual rules in `DESIGN.md`, product context in `PRODUCT.md`, build rules in `docs/development/frontend.md`.

Before changing architecture, read the relevant specification sections, the design document and the ADRs in `docs/adr/`. Do not reopen a decision without a new ADR that explains the alternatives and trade-offs.

## Architectural boundaries
- Modular monolith in one Cargo workspace.
- Modules (`modules/*`) depend on `kernel` and the platform crates, never on each other. They talk to other modules only through `kernel` ports and events.
- Domain and application layers know nothing about Discord, Redis or SQLite types. Adapters implement ports.
- SQLite is the source of truth. Redis holds cache, queues, leases and temporary state, and must be rebuildable from SQLite.
- Market data is collected once per `region_id + type_id` and shared. Never poll per user or per alert.
- No new infrastructure (database, broker, service) without an ADR that justifies it.

## Repository structure
`apps/companion` (composition root, config, HTTP), `crates/` (kernel, platform and observability crates), `modules/` (use cases), `migrations/`, `docs/`, `scripts/`, `spikes/` (throwaway experiments, never imported), `.github/workflows/`. The current layout and dependency graph are in `docs/architecture/`.

## Approved technology stack
Rust (stable, pinned in `rust-toolchain.toml`), Tokio, Poise and Serenity, Axum, Reqwest, Serde, SQLx with SQLite, Redis with Redis Streams, `rust_decimal`, `thiserror` and `anyhow`, `tracing`, Prometheus-compatible metrics, Wiremock, Docker Compose, GitHub Actions. No Node.js, Python or Go runtime. Versions: `docs/research/rust-dependencies.md`.

## Development commands
```
cargo fmt --all -- --check
cargo clippy --workspace --all-targets --all-features -- -D warnings
cargo test --workspace --all-features
cargo build --workspace --release --locked
bash scripts/check-docs.sh
```

## Testing requirements
Test-driven: write a failing test, watch it fail for the expected reason, write the minimum code, watch it pass, then refactor. Cover unit, property-based (money, state transitions, duplicates), integration (SQLite, Redis), mocked external APIs and end-to-end flows. Inject a clock; do not sleep in tests. Live tests against Discord or EVE are opt-in and never use production credentials in CI. Never mark a test as passing that was not run.

## Documentation requirements
Behavior changes update the authoritative document in the same change. Each concern has one document (`docs/README.md`). Significant decisions get an ADR with status, context, decision, alternatives, trade-offs, consequences and reconsideration conditions. Do not silently weaken acceptance criteria or remove requirements.

## Security constraints
- Secrets (Discord token, EVE client secret, OAuth tokens, encryption key) never appear in logs, `Debug` output, errors, fixtures, docs or commits. Use `secrecy` types.
- Verify ownership and authorization in every interaction callback; never trust a component ID as proof.
- OAuth state is random, single-use, short-lived and bound to the Discord user.
- Request only the scopes a feature needs. Keep refresh tokens only for features that require them, encrypted with an authenticated cipher.
- Never retry permanent Discord failures (`50278`, `50007`).
- Respect ESI and Discord rate limits; send `User-Agent` and `X-Compatibility-Date`.

## Dependency management
Pin versions, commit `Cargo.lock`, build with `--locked`. Record why a new crate is needed. Check MSRV against `rust-version` and run `cargo tree -d` for duplicate TLS or HTTP stacks. `cargo audit` runs in CI.

## Database migrations
SQLx migrations only, in `migrations/`, one shared history. Module tables carry the module name as prefix. Never edit an applied migration; add a new one. Store ISK as integer hundredths, timestamps as UTC, enable WAL and foreign keys, avoid holding transactions across network calls.

## Worker requirements
Workers are short-lived: receive a typed job, validate, acquire leases, execute, persist, publish follow-ups through the outbox, acknowledge, terminate. Every worker has typed input and result, a timeout, a correlation ID, retry classification, an idempotency key, a concurrency limit and metrics. Never spawn a task per user or alert; never implement backoff with sleeping tasks.

## Error handling
Typed errors at library boundaries (`thiserror`); `anyhow` only in the binary and tests. Distinguish validation, authentication, authorization, configuration, transient and permanent infrastructure, rate-limit, upstream protocol, missing-data and stale-data errors. No `unwrap()` or `expect()` in production paths unless the invariant is justified in a comment. Messages shown to Discord users are actionable and expose no internals.

## Code review
Review the actual code and test evidence, not summaries. Check specification compliance first, then code quality, then security and failure handling. Fix findings before declaring a task done.

## Definition of done
A task is done when its requirements are implemented, its behavior is covered by tests that were run and passed, regression tests pass, formatting and clippy pass, security and error handling are considered, documentation is updated, review findings are addressed, verification evidence exists, and remaining limitations are documented. A compiling implementation alone is not enough. No placeholder implementations or fake integrations in production paths.
