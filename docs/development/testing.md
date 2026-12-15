# Testing

Authoritative source for test layers and how to run them.

Status: unit, SQLite, Redis and failure-injection tests implemented in Phase 2; mocked-API and Discord end-to-end layers arrive with their phases.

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
Tests in `platform-jobs` and `companion` need Redis. They read `REDIS_URL` and **fail** when it is unset or unreachable; they never skip. Each test uses a random key namespace and removes its keys, so tests share one server. CI provides a `redis:7.4` service and sets `REDIS_URL`. Locally start one and export `REDIS_URL`:
```
podman run --rm -d --name eve-test-redis -p 127.0.0.1:6379:6379 redis:7.4
export REDIS_URL=redis://127.0.0.1:6379
```
Whether `testcontainers` works against podman on this host is unverified (`docs/research/rust-dependencies.md`); until then tests use `REDIS_URL`.

## Current tests (Phase 1)
- `crates/observability/tests/logging.rs`: level parsing, JSON output, double initialization.
- `apps/companion/tests/config.rs`: defaults, required and empty keys, validation, secret redaction, `.env.example` and configuration doc coverage.
- `apps/companion/tests/http.rs`: `/healthz`, graceful shutdown with in-flight and hanging requests, bind failure, SIGTERM.

## Current tests (Phase 2)
- `crates/kernel`: ids, clock, error categories, job envelope, queues and the registration wrapper.
- `crates/platform-storage/tests`: pragmas, migrations, outbox, job executions, schedules.
- `crates/platform-jobs/tests`: streams, retry policy, delayed set, leases, supervisor, dispatcher, scheduler, and `acceptance.rs` (failure injection: duplicate publish, Redis data loss, killed connections, killed workers, poison messages, stale leases).
- `apps/companion/tests/runtime.rs`: startup, migrations, `/healthz`, dependency failures, shutdown.
- Tests use `ManualClock`. A few polls use a bounded `wait_until` with 10 ms steps because the code under test runs in other tasks; one handler-timeout test uses a real 100 ms timeout.

## Phase 6 notification checks

With the isolated Redis instance above, run `cargo test --workspace --all-features --locked --test alerts_e2e`. This sends both alert types to an in-memory Discord sink through the real outbox, Redis Streams and supervisor. It exercises button authorization and verifies that pausing releases collection demand. Run `cargo test --workspace --all-features --locked notification_` for the targeted persistence, account state, timeout, formatting and adapter tests.

Live verification is opt-in. Use a test application, test account and a private installation. Confirm consent, create a repeating alert that already holds and verify the DM arrives after the command has ended. Check scoped prices, timestamps and each button, including after a restart. Confirm the old pause button cannot affect a resumed alert. Repeat with a one-time alert and confirm Pause is absent. Block or uninstall the app, trigger another alert and verify one permanent failure, the profile warning and suppression of later events. Restore access and run a successful test. Verify only new crossings send messages.
