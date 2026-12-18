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
| Web shell unit (Vitest, jsdom) | `apps/web/src/*.test.ts(x)` | `cd apps/web && pnpm install --frozen-lockfile && pnpm typecheck && pnpm test` |
| Web shell browser and accessibility (Playwright, Chromium, axe-core, desktop 1280 and mobile 375 widths, API answered by the test) | `apps/web/e2e` | `cd apps/web && pnpm build && pnpm exec playwright install chromium && pnpm e2e` |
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

## Phase 7 operational checks
All of these run in `cargo test --workspace --all-features` (they need `REDIS_URL`) unless noted.
- `apps/companion/tests/operations_e2e.rs`: two owners share one market (one orders request, one history request, one message each); a partial collection (a failing second page) leaves no snapshot and a later complete one is used; Redis loss after a commit and after a send neither loses nor repeats work; a restart resumes the schedules. The delivery fault matrix (429, transient, exhausted, `50278`, `50007`, unknown outcome) is covered by the `notification_*` tests in `modules/market-alerts/src/tests.rs`.
- `apps/companion/tests/retention.rs`, `crates/platform-storage/tests/retention.rs` and the module `retention` unit tests: what each retention step removes and keeps.
- `crates/platform-storage/tests/backup.rs` and `apps/companion/tests/dbtool.rs`: backup, verify and restore, including refusal paths (existing target, sidecar files, damaged file, newer schema).
- `apps/companion/tests/runtime.rs`: `/readyz`, `/metrics`, the retention schedule and dependency outages.
- `scripts/compose-smoke.sh` (needs docker or podman with a compose provider, and several minutes for the image build; CI runs it in the `compose-smoke` job): an isolated Compose project with fake credentials. It reports `BLOCKED` for the checks that need a real Discord login (`/healthz`, `/readyz`, `/metrics` over HTTP, graceful stop). Run it with `SMOKE_ENV_FILE=<real env file>` to run them. The script has never been run with real credentials.

## Capacity and recovery measurements
`apps/companion/tests/load.rs` is ignored by default. It seeds users and alerts through `AlertService`, then runs collection, evaluation and delivery through the real scheduler, dispatcher and supervisor with real SQLite and Redis, a mocked ESI (one page per market, instant answers) and a recording Discord sink (instant answers). Time is a `ManualClock` advanced 30 s per round, so ESI refresh intervals are simulated. Every alert crosses on the first evaluation: the worst-case burst. Run:
```
LOAD_USERS=1000 LOAD_ALERTS_PER_USER=10 LOAD_MARKETS=1000 \
  cargo test -p companion --release --test load -- --ignored --nocapture
```
Defaults are a small smoke size (50 users, 5 alerts each, 20 markets).

Result on 2026-12-15 (Intel Core i7-8665U, 8 threads, 15 GB RAM, rustc 1.99.1, release build, local NVMe-class disk, Redis 7.4 in podman):

| Measure | Value |
| --- | --- |
| Population | 1,000 users, 10,000 alerts, 1,000 markets (the targets in `docs/product/master-prompt.md` section 25) |
| Seeding 10,000 alerts through the service | 9.3 s |
| Delivering 10,000 notifications after all crossed at once | 925 s, about 10.8 per second |
| Delivery rate at 400 alerts (40 markets) | 12 per second; the rate does not depend on the number of rounds per second, so it is the pipeline's, not the harness's |
| ESI requests over the run | 71,682 orders (about one per market every 5 minutes of simulated time), 4,000 history |
| Database after the run | 500 MB (about 85 hours of simulated time; see below) |
| Online backup of that database | 6.7 s |
| Restore of that backup into a new file, with verification | 10.9 s |

What these numbers do and do not say:
- The delivery rate is the rate of the application's own pipeline against an instant sink. Discord's real direct-message limits will be lower; delivery is paced by the sink's `RateLimited` answers, which the retry policy handles. Whether 10,000 simultaneous crossings are realistic is doubtful; the burst is a stress case.
- ESI: with one page per market a 5-minute refresh costs 6 tokens per 15 minutes per market, so 1,000 markets use about half of the 12,000-token `market-order` group (`docs/architecture/market-data.md`). Items with several pages cost proportionally more. Not measured against the real ESI.
- Database growth: most of the 500 MB is finished jobs (outbox rows with their envelopes, about 0.35 KB each, and execution records). The run advanced simulated time by about 85 hours and ran no retention job, so this is roughly 140 MB per simulated day. With the default `JOB_RETENTION_DAYS=14` the steady state for 1,000 markets is therefore about 2 GB plus alerts, events and history. This estimate predates migration 0010. Budget separately for the execution index and one permanent key per successful job. Shorter detail retention cannot reduce that ongoing growth. This is an extrapolation from one run, not a measurement of a 14-day window.
- Not measured: memory use, command latency during collection, behaviour under real network latency, a real Discord rate limit, recovery of production data. Treat the numbers as an order-of-magnitude check on the targets, not a capacity promise (master prompt section 25 asks for exactly that caveat).
