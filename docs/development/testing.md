# Testing

Authoritative source for test layers and how to run them.

Status: unit and integration tests implemented in Phase 1; Redis, SQLite, mocked-API and end-to-end layers arrive with their phases.

## Approach
Test-driven: write a failing test, watch it fail for the expected reason, write the minimum code, watch it pass, refactor. Never mark a test as passing that was not run. No real-time sleeps beyond short bounded waits; time-dependent logic takes an injected clock (Phase 2).

## Layers
| Layer | Where | Run |
|---|---|---|
| Unit | `#[cfg(test)]` modules next to the code | `cargo test --workspace` |
| Integration | `crates/*/tests`, `apps/*/tests` | `cargo test --workspace --all-features` |
| Property-based (`proptest`) | with the layer it protects, from Phase 4 | same |
| Mocked external APIs (`wiremock`) | integration tests, from Phase 3 | same |
| Live external (Discord, ESI, SSO) | opt-in only, never in CI with production credentials | documented per feature |
| Docs | `scripts/check-docs.sh` | `bash scripts/check-docs.sh` |

## Redis for integration tests
CI provides a `redis:7.4` service and sets `REDIS_URL`. Locally start one and export `REDIS_URL`:
```
podman run --rm -d --name eve-test-redis -p 127.0.0.1:6379:6379 redis:7.4
export REDIS_URL=redis://127.0.0.1:6379
```
Whether `testcontainers` works against podman on this host is unverified (`docs/research/rust-dependencies.md`); until then tests use `REDIS_URL`.

## Current tests (Phase 1)
- `crates/observability/tests/logging.rs`: level parsing, JSON output, double initialization.
- `apps/companion/tests/config.rs`: defaults, required and empty keys, validation, secret redaction, `.env.example` and configuration doc coverage.
- `apps/companion/tests/http.rs`: `/healthz`, graceful shutdown with in-flight and hanging requests, bind failure, SIGTERM.
