# Testing

> **Since G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)) only the Go build exists.** Sections that give `cargo` commands, `#[ignore]` tests or Rust file paths describe the Rust-era suite and are history: they cannot be run any more, and the sources are at the tag `rust-l02-final`. The Go sections below are current.

Authoritative source for test layers and how to run them.

Status: unit, PostgreSQL, Redis and failure-injection tests; mocked-API and Discord end-to-end layers. The suite moved from SQLite to PostgreSQL in the PostgreSQL milestone ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md)).

## Approach
Test-driven: write a failing test, watch it fail for the expected reason, write the minimum code, watch it pass, refactor. Never mark a test as passing that was not run. No real-time sleeps beyond short bounded waits; time-dependent logic takes an injected clock (Phase 2).

## Layers
| Layer | Where | Run |
|---|---|---|
| Unit | `*_test.go` next to the code | `cd backend && go test -race -count=1 ./...` |
| Integration (PostgreSQL, Redis) | `backend/internal/**` with `TEST_POSTGRES_URL`, `TEST_REDIS_URL` | same |
| Property-based (`rapid`) | with the layer it protects | same |
| Mocked external APIs (`httptest`) | integration tests | same |
| Recorded reference results | `contracts/parity/golden` | `go test ./internal/parity` |
| Live external (Discord, ESI, SSO) | opt-in only, never in CI with production credentials | documented per feature |
| Web shell unit (Vitest, jsdom) | `apps/web/src/*.test.ts(x)` | `cd apps/web && pnpm install --frozen-lockfile && pnpm typecheck && pnpm test` |
| Web shell browser and accessibility (Playwright, Chromium, axe-core, desktop 1280 and mobile 375 widths, API answered by the test) | `apps/web/e2e` | `cd apps/web && pnpm build && pnpm exec playwright install chromium && pnpm e2e` |
| Docs | `scripts/check-docs.sh` | `bash scripts/check-docs.sh` |

The CI `test` job disables debug information and incremental compilation to limit disk usage during the full workspace test run.

## Running everything
Database and Redis tests are `#[ignore]`d so that a plain `cargo test` never claims coverage it did not make. One script runs all of them, plus the schema check below it, against disposable services (it never starts or stops anything itself):
```
podman run -d --name eve-test-pg -e POSTGRES_PASSWORD=test -p 127.0.0.1:55432:5432 postgres:17 \
  postgres -c max_connections=300 -c fsync=off -c shared_preload_libraries=pg_stat_statements \
  -c pg_stat_statements.max=200000 -c pg_stat_statements.track_utility=off
podman run -d --name eve-test-redis -p 127.0.0.1:56379:6379 redis:7.4
export TEST_POSTGRES_URL=postgres://postgres:test@127.0.0.1:55432/postgres REDIS_URL=redis://127.0.0.1:56379
bash scripts/test-integration.sh
```
It runs `cargo test --workspace --all-features -- --include-ignored` (without `platform-eve`, whose `--ignored` tests are live network calls, and without the Discord token check and the two load measurements) with `--no-fail-fast`. Many tests run at once and each opens its own pools, hence `max_connections=300`; with the default of 100 an occasional test fails with "timed out waiting for a database connection". The CI `test` job starts the same server, runs `scripts/check-postgres-schema.sh` on an empty database and then this script. Without `TEST_POSTGRES_URL` or `REDIS_URL` a test that needs it fails; it never skips.

The script clears the server's `pg_stat_statements` before the run and checks it after: every statement built at run time must appear among the statements the server executed (see Checked SQL). The statistics hold one entry per test database and survive dropping it, so `pg_stat_statements.max` must be large; the check fails when the server evicted any entry (`dealloc` above 0), because then a missing statement would prove nothing.

## Checked SQL
`cargo test -p platform-storage --test checked_sql -- --include-ignored` prepares every SQL literal of the production code against a freshly migrated database and compares the result with `sql/checked-queries.json`; a second test fails when a statement built at run time is not listed together with the integration test that runs it. Each listed statement also names the statement text the server must have executed; `scripts/test-integration.sh` checks that against `pg_stat_statements` after the whole suite, so a covering test that stops calling its function, or is compiled out, fails the run instead of leaving the statement unchecked. Details, limits and how to regenerate the manifest are in the [ADR 0033 amendment](../adr/0033-postgresql-and-checked-sql.md#amendment-how-the-sql-is-checked-assignment-6). The builds need no database (`SQLX_OFFLINE=true`).

## Redis for integration tests
Tests that touch the database need a disposable PostgreSQL server, never production. `platform_storage::testing::TestDb` (feature `testing`, dev-dependencies only) reads `TEST_POSTGRES_URL`, creates a private database per test, applies the migrations, and drops it when the value goes out of scope, so tests run in parallel without shared rows or sequences. `TestDb::migrated()` and `TestDb::empty()` build one; `t.db` is the `Database`, `t.another().await` opens a second pool for a second claimant or process, `t.url()` and `t.config()` reach the same database. A test that needs it and finds the variable unset **panics**; it never passes silently. Storage tests are `#[ignore]`d so a plain `cargo test` does not claim a run it did not make; run them explicitly:

```
TEST_POSTGRES_URL=postgres://postgres:...@127.0.0.1:5432/postgres \
  cargo test -p platform-storage -- --include-ignored
```

Tests in `platform-jobs` use the same variable together with `REDIS_URL` and fail when either is missing.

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
- `apps/companion/tests/operations_e2e.rs`, tests named `drill_` (Phase 9 job 9.6): the real monitoring evidence providers and sampler over the same stack, with an injected clock. Quiet healthy market (twelve samples, no incident, no upstream request made by sampling); halted evaluation with `/readyz` conditions green (one incident per reason, the carried age never decreases across a newer snapshot, same incidents after a restart, resolution when the consumer returns); delayed delivery (a send that never returns, one `delivery_stuck_sending` incident, one message when it returns); stopped sampler (stale sample reads `unknown`, incidents neither resolved nor duplicated, the pause appears as a history gap). What each drill proves and how to respond is in the [monitoring runbook](../operations/monitoring-runbook.md#drills). A mutation check was run once: with the continuity limit set to zero the halted-evaluation drill fails on the age assertion (`ages [61, 122, 183, 244, 305, 0, 61, 122]`).
- `apps/companion/tests/retention.rs`, `crates/platform-storage/tests/retention.rs` and the module `retention` unit tests: what each retention step removes and keeps.
- PostgreSQL backup and restore are exercised by `scripts/compose-smoke.sh`.
- `apps/companion/tests/runtime.rs`: `/readyz`, `/metrics`, the retention schedule and dependency outages.
- `scripts/compose-smoke.sh` (needs docker or podman with a compose provider, and several minutes for the image build; CI runs it in the `compose-smoke` job): an isolated Compose project with fake credentials. It reports `BLOCKED` for the checks that need a real Discord login (`/healthz`, `/readyz`, `/metrics` over HTTP, graceful stop). Run it with `SMOKE_ENV_FILE=<real env file>` to run them. The script has never been run with real credentials.

## Capacity and recovery measurements
**These figures were measured on SQLite and describe the old engine.** PostgreSQL has not been measured at the target size (1,000 users, 10,000 alerts, 1,000 markets); ADR 0033 assumes no throughput gain. A smoke-size run on PostgreSQL 17 (podman, same machine, release build, 50 users, 250 alerts, 20 markets, every alert crossing at once) delivered about 14.5 notifications per second, made 13,349 pool acquisitions that waited 5.6 s in total, and left a 17 MB database; the sampler alone took 5.3 ms per sample over 20,000 samples with 5.7 MiB of resident growth and 1.5 MB of monitoring history. One run on a laptop, not a capacity promise. Run the target-size command below on the production-class host before relying on any number, and record the result here. The load test no longer times backup and restore (they are `pg_dump` and `pg_restore` now; the restore script prints its own time).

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

### Monitoring overhead (Phase 9, job 9.6)
`apps/companion/tests/load.rs` also measures the monitoring sampler. `LOAD_SAMPLING=1` runs the real sampler (every provider real, one sample per simulated minute) inside the population test above, so the same population can be run with and without it. A second ignored test, `sampler_alone_does_not_grow_memory_and_its_history_stays_small`, takes `LOAD_SAMPLES` samples (default 20,000) with no other work. Run:
```
for mode in 0 1; do
  LOAD_SAMPLING=$mode LOAD_USERS=200 LOAD_ALERTS_PER_USER=5 LOAD_MARKETS=100 \
    cargo test -p companion --release --test load population -- --ignored --nocapture
done
LOAD_USERS=200 LOAD_ALERTS_PER_USER=5 LOAD_MARKETS=100 \
  cargo test -p companion --release --test load sampler_alone -- --ignored --nocapture
```
Results on 2026-12-18 (same machine as above, rustc 1.99.1, release build, Redis 7.4 in podman, `/proc/self/status` for memory). The rounds loop paces itself in wall time, so the simulated time per run differs by a few percent; compare rates, not totals.

Paired runs at 1,000 alerts and 100 markets, three of each, alternating:

| Measure | Sampling off | Sampling on |
|---|---|---|
| Peak resident memory of the test process | 82,172, 82,216, 82,496 KiB | 80,264, 79,952, 79,004 KiB |
| Notifications delivered per second | 12.6, 12.8, 12.7 | 12.9, 13.0, 13.3 |
| ESI orders requests per simulated round | 0.80, 0.81, 0.80 | 0.82, 0.80, 0.79 |
| Write transactions in total (`sqlite_write_duration_seconds` count) | 52,666, 52,072, 52,667 | 57,683, 57,246, 56,072 for about 3,900 samples |
| Mean wait for the write lock | 0.71, 0.74, 0.74 ms | 0.62, 0.58, 0.58 ms |
| Database size after the run | 72.8, 70.8, 72.8 MB | 68.1, 68.8, 67.9 MB |
| Sample duration, p50 / p95 / max | | 3.5-3.6 / 6.4-7.0 / 36-44 ms |

One run of each at the full target population (1,000 users, 10,000 alerts, 1,000 markets, every alert crossing at once):

| Measure | Sampling off | Sampling on |
|---|---|---|
| Peak resident memory of the test process | 587,608 KiB | 573,112 KiB |
| Notifications delivered per second | 11.0 | 11.3 |
| ESI orders requests per second of wall time | 79.1 | 79.0 |
| Write transactions | 390,830 | 342,592 (4,641 of them samples) |
| Mean wait for the write lock | 0.55 ms | 0.70 ms |
| Database size after the run | 541.7 MB | 504.0 MB |
| Sample duration, p50 / p95 / max | | 32.0 / 45.8 / 114.4 ms |

Sampler alone, 20,000 samples at 1,000 alerts and 100 markets (about 14 days of simulated minutes, no retention run): 4.08 ms per sample; resident memory 20,148 KiB before and 20,480 KiB after (+332 KiB); the history is 1,368 buckets, 6,840 series rows and 55 incidents, about 400 KiB by `dbstat`.

What this says and does not say:
- The target (under 10 MiB incremental steady-state memory) is met: the sampler alone grew 0.3 MiB over 20,000 samples, and neither paired comparison shows an increase (the runs with sampling peaked lower, which is run-to-run noise: the means differ by 2.5 MiB at 1,000 alerts and the single pair by 13.8 MiB at 10,000). Resolution is limited by that noise; a regression of a few MiB would not show in the large runs.
- Delivery throughput is the only latency-like measure: the burst drains at the same rate with sampling on. Per-message latency was not measured.
- Sampling made no upstream request: the drills assert every request the mock received was a collection, and the per-round request rate is unchanged.
- Sample duration grows with the population (about 3.5 ms at 1,000 alerts, 32 ms at 10,000 alerts), roughly linearly in active alerts because the evaluation provider reads their coverage. At one sample a minute that is 0.05 % of a core at the target size. Not optimized.
- Write contention: the sampler adds one write transaction per sample (about 1 % of all transactions at full size). At 1,000 alerts the mean lock wait did not rise; at 10,000 alerts it rose from 0.55 to 0.70 ms in the single pair. One pair cannot separate that from noise, and it was not investigated further. Watch `sqlite_write_duration_seconds` after enabling it on a large deployment.
- The 10,000-alert run is also the first memory measurement at the target population: about 560-574 MiB peak for the whole test process, which includes the mock ESI server, the recording sink and all test bookkeeping, so it overstates the application. It is not a capacity promise.
- Database size is lower with sampling only because fewer simulated rounds ran; the monitoring history itself is small (400 KiB for 14 days in the sampler-alone run, so about 200 KiB at the seven-day retention).
- Not measured: real ESI and Discord latency, a multi-day soak, a long-lived process on production hardware.

### Go backend on PostgreSQL (G06.4)
The figures above describe the Rust backend on SQLite and stay as history. The Go backend is measured with one repeatable command that needs only Go and a container engine (podman or docker):

```
bash scripts/capacity.sh           # 1,000 users, 10,000 alerts, 1,000 markets
bash scripts/capacity.sh smoke     # 50 users, 500 alerts, 50 markets, about 7 minutes
```

The script starts a throwaway PostgreSQL 17 (2 CPUs, 2 GiB, `max_connections=300`) and Redis 7 (1 CPU, 512 MiB) with unique container names and random loopback ports, runs `TestCapacityAndRecovery` (`backend/internal/app/capacity_test.go`, skipped unless `CAPACITY=1`) without `-race`, samples the containers every two seconds, writes `results.md`, `results.json`, `run.log`, `container-stats.csv` and `host.txt` under `~/.cache/eve-capacity/<time>` (never a RAM-backed directory) and removes the containers. Everything is synthetic: users, markets, a controlled ESI and a controlled Discord on loopback. It never reads an env file, touches a deployment, a backup or an external service. `CAPACITY_CFG="WORKERS__GLOBAL_CONCURRENCY=8,..."` overrides settings for an experiment; with none, the shipped defaults run. The harness helpers (`backend/internal/testkit/capacity`) have unit tests that run in the normal suite.

What it does, in order: (1) seeds the users by SQL and creates every alert through the alert service from eight callers; (2) a burst in which every alert crosses at once (the worst case; the Rust test used the same); (3) a refresh with unchanged prices; (4) a graceful stop in the middle of a burst and a restart; (5) the same with Redis wiped; (6) Discord answering 503 for a while; (7) a Discord rate limit with `Retry-After`; (8) a cancellation while sends wait for an answer that never comes. The manual clock follows the wall clock all the time, so back-off, reclaiming and ESI's per-minute limit take as long as in service; scenarios add jumps on top, and the first collection of the markets runs the clock ten times faster than the wall because ESI limits history to 100 requests a minute (1,000 markets need ten simulated minutes). The Go build has no Discord gateway connection (interactions arrive over HTTP and the bot sends over REST), so "gateway loss" is exercised as a Discord REST outage.

Budgets, fixed before the first target-size run and never changed to pass: one collection per region and type and refresh interval whatever the number of users or alerts; every notification delivered exactly once; the burst drained at 14.5 notifications per second or better (the Rust reference on PostgreSQL at smoke size) and within 925 s (the SQLite result); peak resident memory of the test process at most 574 MiB (the Rust test process at this population; both include the fakes); the 99th percentile of a connection wait at most 0.5 s with no acquire timeout and no deadlock; `/readyz` at most 500 ms and a list of a user's alerts at most 1 s (95th percentile, no failure) during the burst; the Notifications stream never above the backpressure limit plus one batch; a stop within the shutdown timeout plus 2 s; a restart ready within 30 s. A missed budget fails the test and is listed under "MISSED BUDGETS AND FINDINGS".

Results, the defects the measurement found and fixed, what is still open and the comparison with the build baseline: [capacity results](capacity-results.md).

## Go backend

Run in `backend/` (no Rust toolchain needed):

```
gofmt -l .                       # must print nothing
go vet ./...
go run ./cmd/importcheck .       # package boundaries
go test -race -count=1 ./...
```

Tests that need PostgreSQL or Redis read `TEST_POSTGRES_URL` (a server URL with rights to create databases, for example `postgres://postgres:...@127.0.0.1:5432/postgres`) and `TEST_REDIS_URL`. `internal/platform/pgtest` creates one private database per test and drops it afterwards; `internal/platform/redistest` gives each test its own key prefix and wipes it. Use throwaway containers (PostgreSQL 17 with `max_connections=300`, Redis 7); never point these at a real deployment. Locally a test that finds the variable unset **skips** and says why. When `CI` is set, it **fails** instead, so a missing server in the workflow cannot pass silently. Tests inject clocks and never sleep for time to pass.

`bash scripts/go-smoke.sh` builds the Go image and exercises `compose.yaml` in a project of its own with fake credentials (migrate once, serve, probes, refusal of an unmigrated database, backup, restore drill, database outage, graceful stop). The `compose-smoke` job in `.github/workflows/go.yml` runs it. It never touches `compose.yaml` or a real deployment.

Changing a migration file or adding one: run `UPDATE_MIGRATION_MANIFEST=1 go test ./internal/platform/migrate -run Manifest` and review the diff. The manifest may only gain rows; a test compares it with the rows the Rust migrator wrote (`contracts/sql/sqlx-migrations.json`).

### SQL checks (Go)

All SQL is declared with `pg.Static` or `pg.NewFamily` and run by `pg.Stmt`; there is no way to run SQL text from a variable ([ADR 0033 amendment](../adr/0033-postgresql-and-checked-sql.md#amendment-the-go-statement-layer-g023)). To add a statement: declare it, write a test that runs it with real values, and regenerate the manifest with `UPDATE_SQL_MANIFEST=1 go test ./internal/app -run Manifest`. Give the package a `TestMain` that calls `sqlcheck.Main(m)`, so a statement or family variant that no test ran fails the package. A statement that returns rows counts as run only when a row was decoded or an empty result was read to the end; a result nobody read, or one whose decoding failed, is no evidence. If a statement ports one from the Rust reference, change its row in `contracts/sql/rust-statements.csv` from `unported` to `go` with the Go statement name; `go test ./internal/app -run Rust` fails on an unmapped, duplicated or unknown row.

### Transactions and the outbox (Go)

Run database work through `pg.Pool.InTx`; write events with `pgstore.Enqueue(ctx, tx, ...)` inside it, never from a second connection. Tests that must see a failure mid-transaction return a `*pgconn.PgError` with code `40001` from the function (a retry) or a duplicate event id (a rollback); see `internal/platform/jobs/pgstore/outbox_test.go` and `internal/platform/pg/tx_test.go`. A package that declares statements has a `TestMain` calling `sqlcheck.Main`; the `pg` package's lives in `main_test.go` of the external test package because `sqlcheck` imports `pg`.

### Job engine and recovery (Go)

The engine is `internal/platform/jobs` with its adapters `jobs/pgstore` (PostgreSQL) and `jobs/redisq` (Redis); [ADR 0042](../adr/0042-go-job-engine.md) records the rules. Tests run against the real adapters on the throwaway servers. Nothing sleeps: time is a `clock.Manual`, loops wait through `SetPacer`, and the supervisor's deadlines, lease heartbeats and shutdown grace go through `SetTimer`, so a test fires them by hand.

- `rig_test.go` builds one deployment (database, Redis namespace, adapters, clock). `newRigOn` builds another over a given database and namespace, which is how a restored deployment is stood up.
- Each unit of the engine has its own file: `retry_test.go`, `keys_test.go`, `registry_test.go`, `dispatcher_test.go`, `scheduler_test.go`, `supervisor_test.go`; the adapters have theirs. A guard that matters has a test that fails when the guard is removed (these were checked by editing the guard out and running the package: acknowledging before storing the result, ignoring a held lease, dropping the duplicate check, releasing a lease the handler still holds, skipping the Redis-loss repair).
- `recovery_test.go` is the fault matrix. A "kill" is a store that stops working at the chosen step (`failingExecutions`, `ackLoser`, `diesHolding`) and a worker that is never touched again. The scenarios: killed before the result is stored (the live lease blocks the second worker, then expires, then the effect repeats exactly once), killed after the result is stored (no repeat), a wiped Redis namespace with finished, in-flight, unpublished and waiting-retry jobs, a restored database with a fresh Redis namespace, a replay of the whole outbox, and an unreachable Redis. Every scenario ends with the same check, `assertSettled`: one succeeded execution per key, nothing pending in the outbox, a stream, the delayed set or the dead letters.
- The database copy in the restore scenario is `CREATE DATABASE ... TEMPLATE`, which gives the same content a restore does but is not `pg_dump`. The real backup and restore scripts are exercised by `scripts/go-smoke.sh` against the Go deployment.
- `internal/app/engine_test.go` starts the whole process with a registered job type and follows one event from the outbox to a stored result and the `/metrics` counters. `cmd/companion/main_test.go` covers `companion work-report`.

A handler under test must be idempotent by its key: the recovery tests count effects, and a result that was not stored means one repeat, never more and never after a stored result.

### Identity modules (Go)

Accounts, grants and the Discord side are tested at three levels. The module packages run their use cases against the real PostgreSQL store and a controlled fake of EVE SSO (`internal/platform/sso/ssotest`); they live in `adapters` packages because only adapters may import both an application and a store. `internal/platform/discord` tests the REST client and the interactions endpoint against `httptest` servers with a generated Ed25519 key. `internal/app/identity_test.go` starts the whole application with the real PostgreSQL and Redis, a fake SSO and a fake Discord (`app.Options.SSOBaseURL` and `DiscordBaseURL`), and plays the browser and Discord by signing interactions itself. It is the test of the exit criteria: an old session cannot enter, and the same use cases isolate workspaces through the browser, Discord and (in the grants package) the job entry. The per-workspace lock in `grants/adapters/pgstore` was checked by editing it out (the concurrent-consent test failed with a unique violation). The workspace check of the `grants.sync` entry was also edited out and no test failed, because the token path checks the workspace again; the two checks are defence in depth, and only the second one is proved by a test.

Live checks (`internal/app/live_test.go`) talk to the real EVE SSO metadata and to a dedicated test Discord application and guild. They skip unless `EVE_COMPANION_LIVE=1` is set, fail if `CI` is set, read the test application's id, bot token and guild id from `EVE_COMPANION_LIVE_DISCORD_APPLICATION_ID`, `EVE_COMPANION_LIVE_DISCORD_BOT_TOKEN` and `EVE_COMPANION_LIVE_DISCORD_GUILD_ID`, and change nothing but that guild's slash commands. Never point them at the production application or its token.

### Market flow (Go)

`internal/app/market_e2e_test.go` runs the first complete workflow: the real scheduler, PostgreSQL, the outbox, Redis Streams, the worker and the Discord adapter, against a fake ESI (`fakeESI`: counts order and history requests, serves `ETag` and `304`, and lets a test move the book) and a fake Discord (`dmDiscord`: records each direct message per recipient and refuses chosen recipients with a Discord error code). Time is a manual clock; the test advances it past the refresh interval plus the scheduler's jitter (up to 10%) and then waits for the stored result, so nothing sleeps for time to pass. `waitFor` polls the database for up to 45 seconds and dumps the schedules and the log tail when it times out.

- Two users watching one market cause one order request per refresh and receive their own decisions; a user without consent is not sent anything.
- A crash after a send is simulated at the database boundary (the row is `sending` with an old timestamp and a second job exists for the attempt): the row settles as `unconfirmed` and nothing is sent again. A stored result stays settled after the retention pass has deleted the execution rows (the completion guard keeps the key).
- A refusal with `50007` blocks the user and is never retried.
- Erasing a user removes their alerts and releases the market only when nobody else holds it. A restart keeps demand, schedules and alerts and repairs a missing hold.
- `TestEveryEnvelopeTheRealFlowWritesMatchesItsContract` validates every outbox envelope the flow wrote against `contracts/messages`. It found a real defect (a timestamp written as a string), which unit tests that decoded with the same Go type had hidden.

Seed data only after the first start: the schema is applied by `StartWith`, so a test database is empty before it. A recreated schedule at an identical clock instant reuses its run-slot key and is skipped as a duplicate, so a test that restarts advances the clock first. Not covered: a real process kill and live ESI or Discord. The Rust-versus-Go comparison, including the alert flow, is the [parity harness](#parity-harness-g06).

### Inventory (Go)

Inventory is proved at four levels. The shared cases `contracts/cases/inventory-resolution/resolution.json` (29 cases: nested locations, structure roots, missing parents, cycles, unknown flags, assembled and fitted stock) and `contracts/cases/inventory-console/drafts.json` (7 cases) run against the Go resolver and console, and `contracts/cases/http/stock-writes.json` (21 examples) freezes the seven stock write routes. The stock read shapes are checked in `internal/modules/inventory/adapters/web`, including a null `observed_at_unix_ms` and totals above the per-request limit. The kernel suite (`internal/kernel/inventory`) and the in-memory store run the same conformance functions as the PostgreSQL store (`adapters/pgstore`).

The PostgreSQL tests (`adapters/pgstore`, they need `TEST_POSTGRES_URL`) cover: the last-unit race with many concurrent takers (removing `FOR NO KEY UPDATE` on the workspace row makes it fail), a duplicate request replayed, a release racing a taker, syncs racing reservations, a character removed or erased while holding, a consumed hold that is missing from a newer snapshot, a manual consumed hold at its own update millisecond, floors, aliases that survive a resync, and stock in an unlisted structure shown at its alias. A few of these lock in behaviour that already worked; they were not seen failing first.

`internal/app/inventory_e2e_test.go` starts the real application with a fake SSO and a fake ESI. It checks that an asset sync reaches the stock route and that two workspaces never mix; that disconnecting a grant removes imported stock but keeps manual stock; that unlinking a character removes its snapshots and holds; that deleting the account removes every inventory row and leaves the other workspace whole; that the `grants.sync` outbox envelope (`ScheduledJobDue`) matches its contract; and the disabled states (module off, reservations off, grants off). Workspace deletion also passes without the eraser because every inventory table cascades from `accounts_workspaces`; the character and grant hooks are what the unlink and disconnect tests exercise (removing the purger or the listener fails them).

### Finance (Go)

Finance is tested at four levels. Shared cases first: `contracts/cases/finance-settlement/settlement.json` (settlement and fee reconciliation, pure) and `contracts/cases/finance-wallet/scenarios.json` (wallet adoption, duplicate evidence, purges, limits and erasure against PostgreSQL) are run by Rust (`cargo test -p contract-reference --test finance --locked -- --include-ignored`, the scenarios need `TEST_POSTGRES_URL`) and by Go (`domain/cases_test.go`, `adapters/pgstore/pgstore_test.go`), with strict decoding so an unknown field fails. Property tests (`domain/settle_property_test.go`) cover conservation, order independence and overflow; a mutation of the fee share was caught by 18 tests and a mutation of the one-day adoption window by 4, after a boundary test was added. The store tests (`adapters/pgstore/service_store_test.go`) port the Rust service and store tests through the real store, including the record limit for every kind and the two-workspace erasure.

`internal/app/finance_e2e_test.go` runs the whole flow with a manual clock: consent, the schedule row, the scheduler's `grants.sync`, a fake ESI wallet, the overview with its exact figures, a second period (the clock moves 34 minutes: 30 plus at most a tenth of spread), a failing read and its retry (the clock moves past the back-off), disconnect, account deletion through Discord and the off and imports-off switches. `TestEveryEnvelopeTheFinanceFlowWritesMatchesItsContract` keeps the outbox contract check required by the [build baseline](build-baseline.md#decision-g044); finance publishes no outbox message of its own, so today it validates whatever the grants flow wrote. The Discord interactions carry the real time, so the e2e clock starts at the real time and the Discord steps run before it advances.

### Colonies (Go)

Shared cases come first. `contracts/cases/colonies-forecast/forecasts.json` (19), `colonies-reminders/states.json` (12) and `colonies-pickups/bounds.json` (8) are read by the Rust runner `contracts/rust-reference/tests/colonies.rs` (against the L02 colonies crate; `cargo test --locked -p contract-reference --test colonies -- --include-ignored`) and by `internal/modules/colonies/domain`. The expected values were checked by the Rust runner, never copied from Go output.

- **Domain and application** (no database): forecast, flags, reminder leads, pickup bound, book parsing, the reminder runner against an in-memory queue with the same claim rules, Today items with Rust-compatible evidence, and the grant source with fake ports (`sync_test.go`).
- **Store** (`adapters/pgstore`, real PostgreSQL): atomic replacement of a character's layouts, unobserved against empty contents, one snapshot per read under concurrent writers, reminders reconciled in the commit transaction (a replay adds none, a restart closes the old ones unsent, an expired extractor gets none), propose and confirm with idempotency keys, concurrent confirmations, a proposal racing a character removal, the real queue (sent once, never after a restart, lease, transient failure keeps the nonce), and erasure: two workspaces, the cascade without an eraser, character removal, grant purge keeping confirmed pickups. The services live here and not in `application` because an application test may not import an adapter.
- **ESI, jobs, web:** a controlled ESI server (pins and routes required, bounds, no token in an error, one failed layout discards the read), strict empty payload for the tick, and the HTTP answers. `GET /api/v1/colonies` replays `contracts/cases/http/colonies.json`; the OpenAPI schema and the golden file are checked in `internal/httpcontract` with mutations.
- **End to end** (`internal/app/colonies_e2e_test.go`): browser sign-in, consent for the `colonies` feature at the fake SSO, the periodic `grants.sync` schedule the consent writes (one row, 15 minutes), run by the real scheduler as the manual clock moves (the system-clock test writes the outbox row itself), the layout commit, and with a manual clock the reminder DM once at the 24 h lead, never twice, and never the old reminder after a restarted extractor; partial data (an unobserved factory stores no contents), a forecast labeled assumed, the `colonies-reminders` schedule present after start; propose and confirm a receipt (idempotent, a foreign workspace refused) with the real inventory service holding no stock for forecast, proposal or receipt; and, with the system clock and signed Discord interactions, the two-workspace deletion through `/eve-delete-account`. Every outbox envelope the first test wrote is validated against `contracts/messages`.

Controls run: removing the `pins` and `routes` check of the ESI adapter, the grant check before the commit, and renaming a wire field each made a named test fail; the files were restored. Negative controls of the shared forecast rules (`age > stale`, `left <= tightest`) failed the Go domain runner.

### Contracts (Go)

Shared cases come first: `contracts/cases/contracts-rules/rules.json` (statuses, perspectives, sides, deadlines, phases), `contracts-appraisal/appraisal.json` (17 cases) and `market-depth/ladders.json` (9 cases). The Rust runner `contracts/rust-reference/tests/contracts.rs` (`cargo test -p contract-reference --test contracts`, 3 tests) and the Go runners in `modules/contracts/domain` and `modules/marketdata/domain` read the same files.

- **Domain and application** (no database): the Today attention source and the mapping of the source's failures to Today's vocabulary.
- **Store, service, source and reminders** (`modules/contracts/adapters/pgstore`, real PostgreSQL, the real depth store, controlled fakes for assets, stock, demand and the catalog): imports are idempotent, evidence is recorded once and a contradiction is flagged and never rewritten, items survive a run that did not read them, a backlog of item reads is spread over runs with open contracts first, both perspectives, sealed couriers, partial depth and split stacks, expiry by an injected clock, holds made and released and repaired, manual entries guarded by version and limit, acknowledgement against a concurrent change, workspace isolation, races with account deletion and with a purge, and the reminder runner (one reminder per obligation, deadline and threshold; claims that expire; permanent and transient Discord failures; two runners that never send twice). `TestMain` calls `sqlcheck.Main`, so a statement no test ran fails the package.
- **ESI, jobs, web:** a controlled ESI server (every page or an error, exact ISK text, a 404 on items means hidden, no token in an error), the strict empty payload of the tick with the demand repair that still runs when the reminders fail, and the HTTP answers with ids and money as text.
- **Market data depth** (`modules/marketdata`): the ladders of a book, the stored levels and flags, and the reader's states (not collected, unknown location, quoted, stale).
- **End to end** (`internal/app/contracts_e2e_test.go`): the whole application with a manual clock, a fake SSO, a fake ESI (contracts, items, assets and the Forge order book) and a fake Discord that records private messages. One test follows a character from consent through two perspectives, a sealed courier, hidden items, partial depth from the real collector, stock and reconciliation from the real inventory module, an acceptance and a contradicting acceptance, a cancellation that releases the market hold, a reminder sent once and none for a settled contract or an assignee, and expiry by the clock; it also checks that no token reaches the log and that every outbox envelope matches `contracts/messages`. Further tests cover the disconnect purge and a stale-generation job, imports switched off, the module switched off (no routes, no offer, no schedule, a queued tick accepted and doing nothing) and the deletion of an account with a second workspace left whole. Run them with `TEST_POSTGRES_URL` and `TEST_REDIS_URL` set; without them they skip locally and fail under `CI`.

### Industry (Go)

Shared cases come first. `contracts/cases/industry-rules/rules.json` (102 cases) is read by the Rust runner `contracts/rust-reference/tests/industry.rs` (`cargo test --locked -p contract-reference --test industry`; the expected values come from the L02 crate, never from Go) and by `internal/modules/industry/domain/cases_test.go` and `money_cases_test.go`, with strict decoding. Unsigned numbers travel as decimal strings. Property tests (`domain/property_test.go`) cover the floor and ceiling of material need, splitting a job, the monotone install cost, the job time bounds and the broker fee bounds. The splitting property is "the parts never need more than one unit less than the whole", not "never less": rounding to two decimals before the ceiling lets a split undercut the whole job by one unit (shared cases `split_counterexample_*`, fixed-input Go test `TestSplittingCanSaveOneUnitFixedCounterExample`). The first form failed by chance in CI (PR #68) and was a wrong test, not wrong Go; every rapid package was then run at 100,000 and 1,000,000 checks and 20 times in a loop with no further counter-example.

- **Application and store** (`adapters/pgstore`, real PostgreSQL, because an application test may not import an adapter): the plan console (exact holds, shortfall holds nothing, one blueprint in one live plan, install consumes once, cancel never frees an installed plan, freeze, recovery of abandoned creations and of an inventory outage, concurrent builds of the last stack), the fill-in flow (prefill, adopt, install from an observed job, reconcile, stale data, unknown is never zero), the grant sources (scopes, atomic replacement, a failed second call keeps the old rows, purge per feature), the SDE and cost loads (an unchanged version downloads nothing, an empty table never wipes a snapshot) and erasure (two workspaces, character removal, grant purge). The statements are checked by `sqlcheck`.
- **ESI, SDE, jobs, web:** controlled servers and handlers. The ESI adapter requires its pins and routes, reads every blueprint page, and never quotes a token. The SDE adapter refuses another host, an oversized or cut-off table and a bad row (it names the line). The jobs take only an empty payload. The web tests cover the answers of both routes, the strict delivery body (an unknown field, trailing data, null, a negative or a float is refused), text-encoded figures and that no error shows a cause.
- **End to end** (`internal/app/industry_e2e_test.go`): the flow, the recovery and the erasure tests of the project status. The manual clock moves past the 12 h session, so the test sets a seven-day session. Every outbox envelope the flow wrote is validated against `contracts/messages`.

Controls run: removing the same-origin check of the SDE adapter, strict unknown-field decoding of the delivery body, and changing the install consumption to a release each made a named test fail; the files were restored. Removing the eraser from the composition root did not fail the two-workspace test (the tables cascade from the workspace), so the eraser is proved by its store tests only.

### Logistics (Go)

Shared cases come first. `contracts/cases/logistics-rules/rules.json` is read by the Rust runner `contracts/rust-reference/tests/logistics.rs` (`cargo test --locked -p contract-reference --test logistics`; the expected values come from the L02 crate, never from Go) and by `internal/modules/logistics/domain/cases_test.go` with strict decoding. Volumes are integer micro cubic metres and travel as text. A property test checks that the units that fit never exceed the remaining space.

- **Application** (`application`): the allocator against a consumer-side double of the reservation capability (idempotency key and owner, all-or-nothing with a live context for the give-back, a failed give-back reported, the line moving to the next revision at most three times) and the Today source (items, Rust evidence strings, a failure that hides its cause, a cancelled caller that stays cancelled).
- **Store and service** (`adapters/pgstore`, real PostgreSQL, because an application test may not import an adapter): a fake inventory that honours idempotency keys and can be told to fail a reserve or a release. The tests are listed in the project status; each declared statement must run, or `sqlcheck` fails the package.
- **Web and Discord:** the web tests use a console double (session and anti-forgery token, parsed values reach the console, malformed ids never do, failures map to stable codes, the module off has no routes). The Discord tests check the card limits (25 buttons, 1800 characters), that a button is not proof of ownership, and that every failure is a fixed sentence.
- **End to end** (`internal/app/logistics_e2e_test.go`): the whole process with the real inventory and contracts modules; the project status lists what it covers. The deletion test counts all six `logistics_*` tables for both workspaces, and the outbox test validates every envelope against `contracts/messages`.

### Planning (Go)

Shared cases come first. `contracts/cases/planning-rules/rules.json` is read by the Rust runner `contracts/rust-reference/tests/planning.rs` (`cargo test --locked -p contract-reference --test planning`; the expected values come from the L02 planning crate, never from Go) and by `internal/modules/planning/domain/cases_test.go` with strict decoding. Two property tests check that the three amounts always add up to the need and that competing goals never take more than the pool held.

**L03 build planner, T1 (pure tree and cost rules, `planning/domain`).** [The design](../superpowers/specs/2026-12-31-l03-build-planner-design.md) and [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md) say what the rules are; these tests prove them. They are Go-only: the Rust reference is retired, so no expected value here comes from a Rust run, and the eight `build` cases added to `planning-rules` (to_build, the fourth amount; the older cases omit it and mean 0) are new in L03.
- **Cases, strict decoding.** `contracts/cases/planning-tree/expansion.json` (`domain/tree_cases_test.go`, 28 cases: runs and surplus, the blueprint ME, a part used twice, build-all and chosen parts, recipe choice by owned ME, loops, the five bounds each at the edge and one over with the node named, quantity bounds) and `contracts/cases/planning-tree/cost.json` (`domain/cost_cases_test.go`: the ask-ladder walk with truncation, hauling with rounding up, stock valued at the best bid, a hub offer, sums with unknown and partial parts, and the cheaper marker with its freshness gate and its blocks). The expansion cases use a stand-in material rule (`ceil(base * runs * (100 - me) / 100)`) so values can be read by hand; the real rule stays in industry and is handed to `Expand` as `NeedFunc`.
- **Properties** (`tree_props_test.go`, `cost_props_test.go`, rapid): the four amounts add up for every policy; the demand on a shared part is the sum over its parents and the order of a recipe's materials changes nothing; leaves come first in the build order; a quantity never wraps (an error or every node in bounds); an edge back to an ancestor is always a loop; the ladder walk equals an exact big-integer reference; a sum is order independent and an unknown part never becomes a number; the cheaper mark is only ever set on complete, fresh figures and agrees with the totals; hauling is never rounded down.
- **Limits of what was proved.** The package has no I/O and no clock and imports only the kernel and the standard library (`go list` shows it). `ParsePolicy` does not accept `build` yet, so no route or service can create a build line before T5; the case tests parse it through the `Build` constant.

**L03 build planner, T8 (routes, `to_build` on the wire, facility profile setting).** Go-only; no value comes from a Rust run.
- **Routes** (`planning/adapters/web/trees_test.go`, a fake console): the spec each body must carry and what is refused before a use case runs (unknown members, wrong types, ids with a sign, a second JSON document, a workspace id in a body), the wire form of a tree (an unknown or partial figure never reads as zero, lists are never `null`, text for quantities and money), each action's version and node reaching the use case, the stable error codes with no cause in any answer, session on every route and the token on every write.
- **Over the real application** (`internal/app/planning_trees_e2e_test.go`, PostgreSQL and Redis): every route in `routes.csv` that belongs to the build planner is walked (a route added there without a check fails), anonymous and token-less calls are refused, an unknown or foreign tree is `404`, the facility profile setting accepts only the workspace's own industry profiles and one workspace never sees another's, open trips are the workspace's own, and every answer is validated against `v1.openapi.yaml`. A full tree (recipes, blueprints, prices) is built by the store tests; the run over every module is T10.
- **Facility profile** (`pgstore/tree_profile_test.go`, `industry/application/installs_test.go`, `internal/app/treeports_test.go`, `pgstore/tree_schema_test.go`): the setting is saved per workspace and cleared by a save without it; a name that is another workspace's, unknown, in another case, too long, or unreadable is refused and nothing is saved; the install cost is asked for the chosen profile, and for none when none is chosen; industry's estimate picks the named profile, never another when it is gone, and keeps the single-profile rule with no name; migration 0036 applies on a database whose history ends at 0050, with and without a settings row in place.
- **Parity.** `TestEveryRouteIsCovered` lists the eleven new routes as Go-only (see ADR 0046, amendment T8); the two recorded goldens gain `"to_build": "0"` (reviewed) and `TestGoMatchesRecordedRustReference` still passes strictly.

- **Application** (`application`): the Today source (items, evidence strings, a failure that hides its cause, a cancelled caller that stays cancelled) and the fixed error texts.
- **Store and service** (`adapters/pgstore`, real PostgreSQL, because an application test may not import an adapter): fakes for inventory, colonies, industry and trips that can be told to fail. The tests port the Rust scenarios (one pickup and one shopping requirement with replays that add nothing, a forecast that is never owned, a missed pickup and the explicit replan, the return trip reconciled once, a confirmed pickup received once and never by two goals, the install consuming once, edits that never cancel a committed suggestion, suggestions switched off, the eraser, the workspace delete cascade) and add stable line numbers, a stale refresh rejected, a receipt that belongs to one goal for good, one plan per goal, racing exports and concurrent goals closing a cycle. Each declared statement must run, or `sqlcheck` fails the package.
- **Web** (`adapters/web`): a console double. The session and the anti-forgery token, strict JSON shapes with text quantities and `null` for unknown, empty lists and never `null`, the replan body parsed before the console sees it, a malformed id answers `404`, and failures map to stable codes without the cause.
- **End to end** (`internal/app/planning_e2e_test.go`): the whole process with the real inventory, industry, colonies and logistics modules and a manual clock. The deletion and the outbox tests use the system clock because they sign Discord interactions with the wall time. The deletion test counts all five `planning_*` tables for both workspaces, and the outbox test validates every envelope against `contracts/messages`. The project status lists what the other tests cover.

### Today (Go) and the G05 exit

Shared cases come first. `contracts/cases/http/today.json` (13 frozen examples) and `contracts/cases/attention-today/scenarios.json` are the inputs; the expected values come from the Rust L02 behaviour, never from Go output.

- **Application and memory store:** the shared scenarios run against the real service (ranking by band, due time, rank and key; snooze until the evidence changes; pruning only when the source answered; the snooze limit; unknown keys).
- **Store** (`adapters/pgstore`, real PostgreSQL): put, list and delete per workspace, the eraser, and concurrent snoozes of different keys that must not exceed the limit of 200. Each declared statement must run, or `sqlcheck` fails the package.
- **Web** (`adapters/web`): a console double replays all 13 frozen examples (status, headers, body and the calls that reach the console), the workspace taken from the session only, the key boundary at 200 and 201 bytes, and no error cause in any body.
- **Grants source** (`modules/grants/application`): the reconnect-needed item, a healthy grant and a recovery, the actor's own grants, a hidden cause and a cancelled caller.
- **End to end** (`internal/app/today_e2e_test.go`): the process with all six sources and a manual clock; the project status lists the cases. A source is broken by renaming its table inside the test, which proves isolation without a fake.
- **G05 exit** (`internal/app/g05_exit_e2e_test.go`): the two-workspace account deletion across every module. It reads every table with a `workspace_id` column from `information_schema`, seeds both workspaces and refuses to pass when a non-transient table was not seeded, so a new module cannot be forgotten. Limit: part of the cleaning comes from foreign-key cascades; the erasers are proved by their store tests.
- **Wiring rule** (`internal/archcheck/wiring_test.go`): `go run ./cmd/importcheck .` refuses a non-test file of `internal/app` that imports another module's adapter. The tests show it accepting a module's own adapter and refusing a foreign one, an unlisted file and a shared identifier that is not on the list.
- **Browser harness** (`internal/app/browser_serve_test.go`): skipped unless `G05E_BROWSER_SERVE` (a file for the session details) and `G05E_BROWSER_ASSETS` (the built `apps/web/dist`) are set. It serves a seeded process on `127.0.0.1:58731` until `<file>.stop` appears. It is a tool for looking at the shell, not a check; the project status lists what was and was not exercised.

### Browser and Discord surface (Go, G06.2)

**Real-browser journeys (`pnpm e2e:go`).** Run from `apps/web` after `pnpm build`, with a throwaway PostgreSQL and Redis: `TEST_POSTGRES_URL=... TEST_REDIS_URL=... pnpm e2e:go`. The config `playwright.go.config.ts` starts `e2e-go/serve.sh`, which builds `internal/app`'s test binary and runs `TestServeBrowserJourneys` (`backend/internal/app/browser_journeys_test.go`, skipped unless `G062_SERVE` is set, so it is a tool and `go test` never runs it). It serves two real Go applications on loopback, one with every module on and one with the logistics, planning, industry, contracts, colonies and finance modules off, each with a fake EVE SSO, fake ESI and fake Discord, plus a control server (default `127.0.0.1:59172`) the specs use to queue the next fake login, seed state that only a clock or an upstream can produce, and count rows. Ports and the asset directory can be set with `G062_FULL_ADDR`, `G062_OFF_ADDR`, `G062_CONTROL_ADDR` and `G062_ASSETS`. Each world and pilot uses its own browser context, because cookies are per host and not per port. Two things differ from production: both worlds set `WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE=1000` (the default 20 a minute per address would stop a run that signs in many pilots; the limit has its own Go tests), and the browser rewrites the consent redirect to loopback (the web follows only `https` consent links, the fake SSO is plain `http`; the rewrite changes the transport and nothing else). The specs: `auth.spec.ts`, `workspaces.spec.ts`, `flows.spec.ts`, `a11y.spec.ts`; 11 tests per viewport, desktop 1280x800 and mobile 375x667. The existing mocked suite (`pnpm e2e`) is unchanged and backend-agnostic. `newBrowser` also records what each browser saw go wrong (every `/api` answer of 400 or more with its body, dropped `/api` requests with the reason, page and console errors, the status of every change) and attaches it to a failing test as `browser-trace`; `failedCalls` lets a journey assert none happened. Set the three `G062_*_ADDR` and matching `G062_*_URL` variables to other ports to run beside another copy of the suite.

**Discord surface.**
- `platform/discord` (`interactions_test.go`, `discord_test.go`): command options reach the router as text; an autocomplete is answered with at most 25 choices and never as a message; a router without an autocomplete handler offers nothing; a plain reply is content only and private; registration carries options, choices and the autocomplete flag.
- `marketalerts/application` (`console_test.go`, `delivery_test.go`): the list entry shows every field the Rust reference shows (scope, status, latest price with age, stale wording, regional average with the deviation to two decimals, last firing with its delivery), what is missing is said, pages are bounded in UTF-16 units and clamped, the created reply discloses the regional baseline, the location-buy lower bound and consent, and the notification buttons are offered with the event id (Pause only for a repeating alert). The buttons act only for the user the notification was sent to, refuse an older notification's pause, and answer another user's event as "no alert with that number". The rounding of the deviation is tested in `domain` (ties to even, never "-0").
- `marketalerts/adapters/pgstore`: the last trigger, the sent alert of an event and whether pause is still allowed, each against PostgreSQL. `marketdata/adapters/pgstore`: the catalog searches (prefix first, `%` and `_` literal, marketable items only, limit clamped to 25).
- `marketalerts/adapters/discord`: the six commands' registration is pinned against the Rust names, descriptions, option order, types, required flags, autocomplete flags and choices; the option defaults of Rust; every refusal sentence of the Rust input rules; fixed sentences for use-case failures that expose no cause.
- `app/market_discord_e2e_test.go`: signed interactions through the real application with the controlled ESI and Discord and a manual clock: registration body, autocompletes for item, region, station and the caller's own alerts, a refused input, an alert created through the command, the private message with its three buttons, the list, a stranger's press, info, manage, pause, a second pause, resume, delete, and an average alert with its one-time and scope wording. The signature timestamp comes from the manual clock.
- G06.7F: the pause button's newest-trigger check runs inside the pause transaction. `pgstore` tests `TestAPauseRacingANewerCrossingIsRefusedInsideItsOwnTransaction` (a blocked pause, a concurrent uncommitted newer crossing, then a refusal that changes nothing) and `TestPauseIsAllowedOnlyForTheNewestSentTriggerThatStillOffersIt`; registration tests pin the `u32` bounds poise adds (`period` 0 to 4294967295, `page` 1 to 4294967295).
- Compared against the Rust source by reading, not by running both side by side: command names, descriptions, option names and order, choices, embeds and the DM buttons. `eve-trips` had a different description; it now matches. Command registration against real Discord was not run.

### Parity harness (G06)

`backend/internal/parity` runs the pinned Rust reference (tag `v0.1.0-rc.6`, plus a test seam) and the Go candidate through the same scenarios and compares what they return and what they leave in PostgreSQL after every step. It reuses the comparison engine in `internal/compare`; there is no second runner.

- **Isolation.** Each backend gets its own disposable PostgreSQL database (migrated from the one shared history, then loaded with `contracts/parity/snapshot.sql`, the same synthetic snapshot for both), its own Redis key namespace, its own fake EVE SSO and recording Discord, a fixed clock and no production data or credentials. Scenario ESI answers come from `contracts/parity/scenarios/*.json` (`seed.esi`); each backend reads a controlled static data export (`harness_sde_test.go`, served on loopback, the reference's seam variable `PARITY_SDE_BASE_URL`) so neither backend can make a live call; by default the export holds exactly the catalog rows of the snapshot, so the import every start makes is invisible to the other scenarios. Nothing is mirrored from production.
- **Rust seam.** `contracts/parity/rust/clock-seam.patch` adds three test hooks to `apps/companion/src` of the extracted tag: a clock override and two base URLs (SSO, SDE) read from environment variables that do nothing when unset. `contracts/parity/rust/parity_server.rs` is an `#[ignore]` test that starts the reference with a manual clock and a recording Discord gateway and serves a small control API. `scripts/parity-rust.sh` extracts the tag with `git archive` (the working tree is never touched), applies the patch, builds, and prints the executable's path.
- **What is compared.** Per step: status and body of the answer, the durable state (every table of the public schema except the declared ones) after the backends have finished the background work the step caused, and the same again after a replay of the request. At the end: every ESI request (as a sorted list, so a different count or request differs) and every direct message. Reads are compared too, because a read of Today can refresh planning and prune snoozes. Generated identifiers are mapped to aliases by order of first appearance in answers and state alike, so a row that points at another row still points at it.
- **What may be ignored.** Only what `contracts/parity/normalise.json` declares, each with a reason: the CSRF token; error-message wording; the outbox surrogate counter; the scheduler's random spread of a run's due time and of the key that ends with it; trace correlation ids (which of two concurrent triggers of one market sends a message is a race, and Go differs from Go on it); the query of the authorise URL (random state and PKCE challenge, per-backend host); the Prometheus text of `/metrics`; migration bookkeeping. A test refuses a rule on a column or key that names a business value (ISK, quantity, time, ownership, status). `TestTheComparisonSeesEveryKindOfDifference` changes ISK, a quantity, a time boundary, an owner, evidence, a reservation state, a sync time, a goal line and a row count in one copy of the snapshot and requires each to show.
- **Known gaps: none.** Behaviour Go lacks is not an incidental field, and since G06.7G the list `contracts/parity/known-gaps.json` is empty and must stay so: `TestNoBehaviouralGapOrQuiescenceExclusionIsOpen` fails when a gap is listed, when a row filter or table rule names one, or when `quiesce_ignore` hides queued work of one backend from the quiescence check. The `parity` job of the Go workflow runs with `PARITY_STRICT_GAPS=1` and `PARITY_REQUIRED=1` (`TestCIRunsParityStrictAndRequired` fails if either leaves the workflow), so a difference fails the job instead of being tolerated. The gap machinery (`gapOpen`, `TestKnownGapsStillDiffer`) stays for a future owner decision, which must change those tests on purpose.
- **Coverage.** 19 scenarios (13 route and module scenarios, 235 steps, 21 with an immediate replay; the three grants-sync scenarios of G06.7A, a sealed grant against a controlled ESI: success, rate limit, outage; and the three static-data scenarios of G06.7D: a richer release, a malformed release that must keep the catalog, an unchanged release that must cost no table download; they also compare the requests each backend made to the export): identity, inventory, colonies and Today, contracts, logistics, finance, industry, planning, grants, platform probes with monitoring and web, market data with market alerts (three alerts on one market, seeded by SQL, because the reference creates alerts only through the Discord gateway), and the two disabled-module scenarios (every module off; every optional feature off). `TestEveryRouteIsCovered` fails when a row of `contracts/http/routes.csv` is neither named by a scenario's `covers` nor listed in `goOnlyRoutes` (`internal/parity/guard_test.go`), and `TestEveryModuleIsExercised` when a module has no scenario. A route added after G08 (the L03 planner routes, [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md)) has no Rust reference and so no recorded scenario: it goes on `goOnlyRoutes` with the Go test that proves it, and the guard fails if that test is missing, if the route is not in `routes.csv`, or if a scenario covers it later.

Since G08 the Rust reference is not built any more. Its results are recorded in `contracts/parity/golden/<scenario>.json` and the comparison is `TestGoMatchesRecordedRustReference` (see [Go-only expected cases](#go-only-expected-cases-and-recovery-check-g08)):

```
cd backend
TEST_POSTGRES_URL=... TEST_REDIS_URL=... go test -count=1 -v ./internal/parity
```

The Go-versus-Go determinism run (every scenario twice against Go, which must agree) runs with `PARITY_DETERMINISM=1`. The route and module guards, the gap list check and the self-tests always run. The golden files are frozen: change one only as a reviewed change of expected behavior.

Limits: the Rust reference can be commanded over the Discord gateway only, so the six alert commands are not driven (the alert messages, with their buttons, are compared); the ESI answers are recorded and static per path, so a market that changes price over time is not modelled; monitoring answers 404 in both backends, but the `monitoring_*` tables are compared exactly since G06.7E, with no rule in `normalise.json`: the harness seeds the `monitoring-sample` schedule disabled and takes one sample at rest per clock instant (`sampleAtRest`), because a sample at the instant of other due work races with it in both backends, so the cadence is not shown by parity; the Go sample lists a gateway that never reports only under the harness, because the reference always lists one; the browser is not involved (G06.2). A grants sync with a sealed credential is run by the `grants-sync*` scenarios (G06.7A): the step method `CONSENT` performs a full authorisation against the stand-in SSO, the `sealed` rule in `normalise.json` opens each side's stored refresh token and compares whether it is the newest the stand-in issued, and the `retry_jitter` rule checks a retry time against the equal-jitter window. The first run of the hourly `grants.rotate_keys` job is compared; its later runs are left out by a `later_runs` row filter, because the scheduler spreads each by up to a tenth of the interval at random and so which step it falls in differs between two runs of one backend. Keep one job and one source of a grant per step in such scenarios, and do not exhaust a rate-limited job (Go allows 50 attempts, Rust four).

### Integrated recurring jobs and what the parity rules still normalise (G06.7G)

`internal/app/integrated_jobs_e2e_test.go` puts the jobs the earlier G06.7 changes ported one by one into **one** process: the real scheduler, outbox, Redis Streams and worker, real PostgreSQL and Redis, a manual clock, a stand-in SSO, a controlled ESI host (answer mode, a gate that holds one request) and a controlled static data host. Synthetic data only.
- `TestTheFourRecurringJobsRunTogetherOnOneSchedulerAndEachHasItsEffect`: the four schedules (`retention`, `monitoring-sample`, `sde-sync`, `grants-rotate-keys`) exist with their contracted type, queue and interval; each runs once from the scheduler; the process stops, the key is changed (the old one stays as `ENCRYPTION_KEY_PREVIOUS`), old finished work and a nine-day-old monitoring bucket are planted, and a day later all four run again: retention removed the old work and the old bucket and kept current monitoring data, the catalog moved to the new release, the credential was re-sealed under the new key id, and the next import (refresh with the re-sealed credential, a read of ESI) still works.
- `TestOwedPurgesAreRetriedByTheScheduleEvenWhenTheImportIsSwitchedOff`: a purge fails after a disconnect (a trigger blocks the delete), stays owed across a restart with the inventory import switched off, and is finished by the hourly schedule alone once the obstacle goes.
- `TestALateSyncCannotWriteIntoAGrantThatWasReconsentedMeanwhile`: a sync is held at ESI, the player disconnects and consents again, the new grant imports its own list, the old request is released, and the new grant's stock, sync state and snapshot are unchanged.
- `TestASealedGrantSyncSucceedsFailsAndRecoversWithControlledUpstreams`: success, ESI 503 (the source turns stale with a failure counted, the stock is untouched), recovery, then 403 (the grant needs reauthorisation and its schedules stop).
A restart in these tests moves the manual clock first: the key of a schedule's run is the instant it was due, so restarting at the very same instant would repeat a key that already ran (a property of the test clock, not of production).

**Classification of what the parity harness does not compare literally.** Genuine behavioural gaps: none (the list is empty). Incidental normalisations, each with its reason in `contracts/parity/normalise.json` or the harness: the CSRF token; error-message wording; the outbox surrogate counter; the random spread of a schedule's due time and of the key that ends with it (`tick_keys`, `jitter`, `later_runs` of the hourly key-rotation run: the spread decides which step a later run falls in; the first run, due at the scenario's first instant, is compared in full); trace correlation ids; retry back-off jitter; sealed credential bytes (each backend opens its own and the refresh token inside is compared); the random parts of the authorise URL; `/metrics` text; migration bookkeeping. Harness behaviour, not a rule: the `monitoring-sample` schedule is seeded disabled and sampled once at rest per clock instant (`sampleAtRest`), so the sample's *content* is compared and its cadence is not shown by parity (the Go cadence is proved by `internal/app/monitoring_e2e_test.go` and the integrated test above). No job type, schedule or table of either backend is hidden; the only rows left out are the later runs of the hourly key-rotation job (`later_runs` above).

### Build timing (Go and Rust)

`bash scripts/bench-build.sh go|rust|rust-sep [reps]` measures the cases the plan lists; results and method are in [build baseline](build-baseline.md). It needs `BENCH_DIR` on a disk filesystem, builds in detached worktrees of HEAD, removes its directory afterwards and never writes to the repository. A test case counts the tests it executed and fails when none ran or any was skipped.

### Cutover tool (G06.5)

`backend/internal/platform/cutover` and `backend/cmd/cutover` ([ADR 0044](../adr/0044-cutover-ledger-and-retirement.md); operator steps in [backup and restore](../operations/backup-restore.md#cutover-to-the-go-backend-rehearsed-on-synthetic-data)). The tests need `TEST_POSTGRES_URL` and `TEST_REDIS_URL` (throwaway containers only) and fail under `CI` without them. Every row is synthetic (counters and placeholder names; `seed_test.go`); nothing is read from a deployment, and no test connects to anything but the disposable databases it creates and drops.

| Behaviour | Test |
|---|---|
| Dry run is the default, reports rows by data class (15 classes), writes nothing (a digest of every table is unchanged), does not even create the ledger and writes no Redis key | `TestDryRunReportsEveryDataClassAndWritesNothing` |
| Every pending effect has a class and an action: outbox (7 classes), running attempts, notifications (5), reservations, holds, reminders, pending purges and removals, schedules (5), grants | `TestEveryPendingEffectIsClassified` |
| An outbox row of an unknown type, or a notification awaiting its block repair, blocks the apply and leaves no ledger | `TestUnclassifiedAndBlockingEffectsRefuseTheApply` |
| Sends that may have left the system need `AcceptUncertain`, in the dry run too | `TestUncertainSendsNeedExplicitAcceptance` |
| Wrong database name, no history, altered checksum and a migration this build does not ship are refused | `TestRefusesTheWrongDatabaseAndTheWrongSchema` |
| Another session on the database, and a live consumer in the legacy Redis namespace, are refused (the legacy keys are never touched) | `TestRejectsActiveWriters` |
| The new Redis namespace must be empty and different from the legacy one | `TestTheRedisNamespaceAfterTheResetMustBeFresh` |
| After an apply: business tables byte-identical, sealed credentials untouched, no outbox row that could publish or recover, retired rows archived with their class and never recorded as executed, running attempts closed as `CutoverRetired`, no notification that could send, uncertain sends `failed` and never resent, every grant `needs_reauth` with an advanced generation, grant schedules gone, overdue schedules at the boundary, the marker bound to the fresh namespace, nothing written into it | `TestApplyRetiresEffectsWithoutTouchingBusinessRecords` |
| The real Go outbox (`Claim`, `RecoverUnfinished`, `PendingCount`) finds the legacy rows before the reset on a control copy and nothing after it | `TestTheGoDispatcherFindsNoLegacyWorkAfterTheReset` |
| A second run, apply or not, with or without `AcceptUncertain`, cannot discard or change Go-era work (outbox row, notification, schedule, fresh consent, running attempt) | `TestASecondRunCannotDiscardNewGoWork` |
| New work after the fence of an unfinished run blocks it and is left alone | `TestNewWorkAfterTheFenceBlocksAnUnfinishedRunInsteadOfBeingDiscarded` |
| **Interruption matrix.** For each of the 9 phases (prepare, fence, grants, schedules, outbox, notifications, executions, verify, complete), a crash inside the phase (rolled back whole) and a crash right after its commit (18 cases): the recorded phases are exactly the finished ones, the Go start gate fails until the `complete` commit, a dry run in between changes nothing, a resumed apply ends in the state of an uninterrupted run (digest of all touched tables and every archive), and a repeat is a no-op | `TestInterruptionAtEveryPhaseBoundaryIsSurvivable` |
| A second run cannot start while one holds the advisory lock | `TestTwoRunsCannotOverlap` |
| The tool's event types equal the job registry plus the scheduler's event | `TestEveryJobTypeOfTheRegistryHasARule` |
| The Go server with `DATABASE__REQUIRE_CUTOVER` refuses to start, and to migrate, without the marker, and with a marker for another namespace | `internal/app/cutover_gate_test.go` |
| Command: usage errors exit 2 and never print a URL, dry run is the default, a blocked run exits 1, an apply needs the confirmation and a repeat exits 0 | `backend/cmd/cutover/main_test.go` |

Phases are interrupted with `Hooks.BeforeCommit` and `Hooks.AfterCommit`, which stand in for a process dying; the clock is injected, so nothing sleeps. A real kill of the process, a lost connection and a power cut are not simulated, only their effect on the database (a transaction that did or did not commit). Not tested: any production-shaped data, the real Rust Redis key layout, the size and timing of a real copy.

### Cutover rehearsal (G06.6)

`bash scripts/rehearse-cutover.sh` rehearses the G07 switch on **synthetic data** in disposable containers (PostgreSQL 17, Redis 7, unique names, random loopback ports, removed on exit), and prints every phase with its time. It loads `scripts/rehearsal/seed-rust-era.sql` (invented rows, fixed timestamps) into a database with the L02 schema (migrations 0001 to 0050, applied by the Go migrator into the shared `_sqlx_migrations` table; no Rust image runs), builds `cutover` and `companion` from the checkout, and uses the real `scripts/backup.sh` and `scripts/restore.sh` through `scripts/rehearsal/compose-shim.sh`. It never reads an env file, the backups directory or a real database, sets no live credential, points ESI at a closed port and sets no Discord public key. Output goes to `$REHEARSAL_OUT` (default `~/.cache/eve-rehearsal/<time>`; a RAM-backed directory is refused). It needs `podman` or `docker`, `curl` and the Go toolchain, and exits 0 only when every check passed. A run is about a minute.

| Run | What it shows |
|---|---|
| 0 | An altered migration checksum: `restore.sh` refuses the backup and leaves no database; the `cutover` tool refuses the copy and writes no ledger |
| A (abort) | Backup, restore, dry run blocked by uncertain sends, an apply without acceptance writes nothing, apply, facts, Go refuses a namespace the marker does not name, rollback: the original dumps byte-identical, legacy Redis untouched, the backup still restores |
| B (switch) | Final backup, restore, dry run, apply, business records identical to the source, repeat apply changes nothing, Go ready with the gate, work report shows no legacy publication, Go refuses to start without an encryption key |
| D | `FLUSHALL`, then Go is ready again and republishes nothing from the Rust era |
| C | The stock table made unavailable: Go still starts, the carried purge and removal stay owed, the next start finishes them |
| E | A Go-era backup restores with a `PATH` that has no Rust tool, the restored copy reports the cutover complete, a fresh namespace is refused with the gate on and accepted without it |

The same claims run in CI, in process, with fakes, in `backend/internal/app/rehearsal_e2e_test.go` (needs `TEST_POSTGRES_URL` and `TEST_REDIS_URL`): `TestRehearsalRefusesAnAlteredMigrationChecksum`, `TestRehearsalAbortBeforeTheApplyChangesNothing`, `TestRehearsalSwitchRetiresRustEffectsAndGoStartsCleanly` (apply, gate, an uncertain send that stays `failed` and is never sent, a job committed before acknowledgment that never runs again, no legacy publication, an old session refused, exactly one message for the first Go-era crossing and none for the seven Rust-era notifications, carried purge and removal finished by the start, fresh consent sealing with a Go key, a wiped Redis, a repeat of the tool), `TestRehearsalAFailedCarriedPurgeStaysOwedAndIsFinishedOnTheNextStart` (failed first, which found that the Go start finished no carried removal or purge) and `TestRehearsalGrantKeys` (no key, a Rust-sealed row, a missing key). The manual clock is injected; the waits poll for background loops as the other end-to-end tests do.

Not covered, by design: any real data, the Rust image, real Discord, EVE or ESI, and a real kill of a process. The rehearsal does not show the retention or monitoring jobs running; retention is covered by `internal/app/retention_e2e_test.go` (G06.7C) and the monitoring sample (G06.7E) by `internal/app/monitoring_e2e_test.go`.

### Go-only expected cases and recovery check (G08)

- `contracts/parity/golden/<scenario>.json` is the recorded, normalised result of the pinned Rust reference (`v0.1.0-rc.6` plus a clock seam, recorded 2026-12-31, strict, 19 scenarios) for each parity scenario. `go test ./internal/parity -run TestGoMatchesRecordedRustReference` replays every scenario on Go and compares; it needs PostgreSQL and Redis (`TEST_POSTGRES_URL`, `TEST_REDIS_URL`) and no Rust. The files are frozen. To re-record you need the tag `rust-l02-final`, a Rust toolchain and the recording code of the commit before the removal.
- `contracts/frozen/` holds what the Go tests used to read from the Rust sources: `rust-config-keys.txt`, `rust-dynamic-statements.txt`, `rust-tests.txt`. `bash scripts/go-coverage.sh check` reads `rust-tests.txt` now that the sources are gone; `bash scripts/go-coverage.sh retire` listed the rows that still needed a disposition.
- `bash scripts/verify-go-recovery.sh DUMP [LIVE_FINGERPRINT]` restores a Go-era backup into throwaway containers, scrubs the grants, starts Go with placeholders only, empties Redis and starts again. It reads no env file and no live service; the dump is its only input. See the [G08 gate](g08-retirement.md).
