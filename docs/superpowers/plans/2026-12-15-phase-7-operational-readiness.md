# Phase 7 — Operational readiness

Planned on 2026-12-15 after [PR #6](https://github.com/kaije5/eve-discord/pull/6) and [PR #7](https://github.com/kaije5/eve-discord/pull/7) merged at or before `7dfd515`. No Phase 7 implementation or verification is claimed here.

**Goal** — Run the companion on one Linux host, diagnose failures, bound storage growth and demonstrate recovery without silently losing work or repeating known deliveries.

Follow the [master prompt](../../product/master-prompt.md) §§11.7, 13–14, 21–28 and 30, the [approved design](../specs/2026-12-14-eve-companion-mvp-design.md) §§3–7 and 10, and [ADRs](../../adr/) 0004–0008, 0011, 0013–0017 and 0023. Record significant new decisions in an ADR before implementation. Phase 8 owns the final release review.

**Execution order** — Each numbered section is a proposed reviewable change. Start with instrumentation. Prove recovery in step 2 before enabling deletion in step 3. Use the deployment from step 4 for the restore drill in step 5. Finish with fault and load evidence on the resulting system.

For each behavior, write a failing test, observe the expected failure, implement, rerun and refactor. Use an injected clock and explicit synchronization. Use real SQLite and isolated Redis namespaces (`REDIS_URL`), with disposable Redis instances for interruption tests. Keep live requests opt-in. Update the cited authoritative docs and [project status](../../project-status.md) with actual results and blockers after each change.

## 1. Make failures visible

Work in `crates/observability`, `apps/companion/src/{http,runtime,wiring,main}.rs`, platform adapters and module workers. Extend `apps/companion/tests/http.rs` and `crates/observability/tests/logging.rs`.

- [ ] Test that existing `/healthz` stays 200 during dependency failures. Add bounded `/readyz` checks for migrated, reachable SQLite and reachable Redis. Return a sanitized 503 on failure or timeout and recover to 200 without restarting. Discord and ESI outages do not affect these probes. Reject callback paths that collide with operational routes.
- [ ] Expose Prometheus text at `/metrics`. Reuse job and delivery counters. Test the complete §22 inventory against controlled operations and repeated scrapes.

| Source | Required metrics |
|---|---|
| Dispatcher, streams and supervisor | `jobs_queued_total`, `jobs_completed_total`, `jobs_failed_total`, `job_duration_seconds`, `job_queue_depth`, `workers_active` |
| ESI and market collection | `esi_requests_total`, `esi_rate_limited_total`, `market_data_age_seconds`, `cache_hits_total` |
| Evaluation and delivery | `alerts_triggered_total`, `notifications_sent_total`, `notifications_failed_total` |
| Storage | `outbox_pending`, `sqlite_write_duration_seconds` |

- [ ] Define units, histogram buckets, retry versus terminal counts, active-market age aggregation and unavailable gauges. Bound collection cost and keep scrapes responsive during Redis loss. Test that identifiers, URLs, payloads and free-form errors never become labels. Keep exporters outside domain code.
- [ ] Capture JSON logs through startup failure, enqueue, retry and completion. Verify job and correlation IDs, worker type, attempt, duration, ESI endpoint category where relevant and result classification. Check redaction on failure paths including OAuth callbacks. Add PromQL examples and response steps for backlog, stale markets, rate limits, delivery failures and slow writes to [observability](../../operations/observability.md).

Run `cargo test -p observability -p companion --all-features` plus affected adapter and module tests.

## 2. Prove the recovery boundary before pruning

Work in `crates/platform-storage/src/{outbox,executions}.rs`, `crates/platform-jobs/src/dispatcher.rs` and their integration tests.

- [ ] Reproduce loss of the Redis epoch with published work older than, exactly at and newer than the configured job window. The dispatcher currently passes a cutoff to `reset_unfinished_published`. A 14-day detail policy alone cannot establish completion. Include a future notification retry, an abandoned job, a success, a terminal failure and a dead letter.
- [ ] Define a durable completion rule for each case. Recover eligible unfinished work in bounded batches regardless of age. Preserve retry deadlines and attempt limits, prevent resurrection of terminal jobs, and make interruption halfway through rebuilding safe. Test repeated rebuilds, a duplicate stream entry and a second crash before the epoch is restored.
- [ ] Demonstrate when a completed outbox row and a success guard can safely expire together. If late replay remains possible, retain the guard or introduce a durable compact record with a new ADR and forward migration. Measure retained records in step 7. Document the result in [Redis recovery](../../architecture/redis.md) and [worker architecture](../../architecture/worker-architecture.md).

Run `cargo test -p platform-storage -p platform-jobs --all-features`.

## 3. Apply bounded retention

Use the existing four settings in `apps/companion/src/config/database.rs`. Register typed cleanup work on the maintenance queue through the existing SQLite scheduler and supervisor. Keep deletion queries with the owning platform or module adapter. Wire them in the composition root without cross-module imports.

- [ ] Test the following defaults, overrides and exact UTC cutoff boundaries. Seed more than one batch and run cleanup twice, including rollback, restart and concurrent evaluation or delivery.

| Default | Deletion rule to prove |
|---|---|
| Snapshots 30 days | Only the latest snapshot exists per subscription. Preserve required active data. Remove expired unused location rows and their snapshot together. Verify reacquisition fetches valid data. |
| Daily history 365 days | Compare UTC epoch days. Preserve required baseline windows and keep cached averages and validators consistent after pruning. |
| Job details 14 days | Clean finished execution details and completed outbox records under step 2's rule. Preserve pending, in-flight, retryable and unresolved work. |
| Events 90 days | Retire terminal event and delivery history together. Protect pending, sending, blocking and eligible legacy crossings. Remove soft-deleted alerts only after dependent work and history are gone. |
| Active user configuration | Retain until explicitly removed. Verify expired temporary data disappears through TTLs. Preserve live leases and login state. |

- [ ] Use indexed bounded transactions, a finite per-run budget, a lease, timeout, concurrency limit, correlation and idempotency keys, classified retries and row counts. Test no starvation when protected rows sort first. Add only forward SQLx migrations for necessary indexes or state. Verify fresh install and upgrade from migration 0008.
- [ ] Document cadence, supported settings, exceptions and full account deletion in [data retention](../../security/data-retention.md), [configuration](../../operations/configuration.md) and [database](../../architecture/database.md). Define and test an authorized deletion procedure covering owned data, shared demand, pending deliveries and backup expiry. Keep `/eve-logout` limited to unlinking. Document any deletion capability still missing.

Run the storage, jobs, market and account suites plus `cargo test -p companion --all-features`.

## 4. Start and stop the two-container deployment

- [ ] Add `compose.yaml` and a repeatable smoke check under `scripts/`. Check rendered configuration without printing secrets. Pin image versions, persist Redis AOF and local SQLite data separately, keep Redis unpublished and bind the app to host loopback only. Confirm the app reaches Redis by service name.
- [ ] Review `Dockerfile`, `.dockerignore` and `.env.example`. Test non-root UID 10001, data volume permissions, read-only application files, actual health-check port, and SIGTERM with a stop grace period longer than the configured drain timeout. Use liveness for container health. Verify AOF enabled and data surviving container recreation.
- [ ] Run `docker compose config --quiet`, build and start with valid test configuration, probe all three routes, recreate containers and verify persisted state. Startup contacts Discord. Record a blocked authenticated smoke test separately if credentials are unavailable. A rendered configuration or image build alone cannot pass this gate.
- [ ] Update [deployment](../../operations/deployment.md) with prerequisites, resources, upgrade and rollback, host loopback mapping to the container listener and callback-only Tailscale Funnel on port 10000. Verify HTTPS callback routing and that operational paths stay private on an authorized test host. Leave existing port 443 untouched.

## 5. Restore into an isolated environment

- [ ] Add backup and restore scripts and a disposable drill under `scripts/`. Seed committed data in the WAL, active schedules, evaluation state, pending work, a prior send and an unresolved claim. Use SQLite online backup or `VACUUM INTO`. Test interrupted backup, corrupt input and refusal to overwrite a live database.
- [ ] Restore with writers stopped into a fresh volume without stale WAL sidecars. Verify integrity, foreign keys, migration compatibility, permissions and representative rows before switching over. Keep the prior volume for rollback. Use a fresh Redis namespace and mocked outbound services. Verify schedules resume, pending work drains, recorded successes stay complete and abandoned claims follow ADR 0023.
- [ ] Test Redis AOF restart separately from total Redis loss. Explain loss of temporary OAuth state and how to restart login. An older backup can predate an accepted DM. Document reconciliation before resuming sends and the limits of nonce deduplication.
- [ ] Record runnable commands, restricted storage, off-host copies, backup frequency and expiry recommendations, measured recovery time and potential data loss in [backup and restore](../../operations/backup-restore.md) and [disaster recovery](../../operations/disaster-recovery.md). Include rollback and failed integrity check procedures.

## 6. Exercise the complete flow under failure

Extend `apps/companion/tests/alerts_e2e.rs` and runtime tests. Use the real scheduler, dispatcher, supervisor, SQLite and Redis. Mock ESI and Discord at their boundaries. Run `cargo test -p companion --test alerts_e2e --all-features`.

- [ ] Assert all ten §24 steps from two owners creating alerts on one shared market through collection, snapshot and outbox commit, evaluation, crossing, private send and persisted outcome. Check request counts, durable rows and observable outcomes.
- [ ] Inject duplicate jobs, partial pages, stale observations, Redis interruption after commit, worker death before acknowledgement and application restart. Assert no partial snapshot, regressed state, lost eligible work or repeated recorded send.
- [ ] Exercise 429, transient failure, exhausted retries, 50278, 50007, recovery by explicit test, and a crash between send and result persistence. Check deadlines, four-attempt ceiling, account isolation, suppression, `blocking` repair and `unconfirmed` without automatic resend. Preserve the documented ambiguous-timeout limitation.
- [ ] Add deterministic cases to CI and document reproduction in [testing](../../development/testing.md). Write [troubleshooting](../../operations/troubleshooting.md) from observed symptoms, safe diagnostics and verified recovery steps.

## 7. Measure capacity and close the phase

- [ ] Add an opt-in reproducible Rust load test under `apps/companion/tests/` with a fixed seed, isolated storage, mocked paginated ESI and a controlled notification sink. Compare idle and collecting runs at 1,000 users, 10,000 alerts and 1,000 distinct region/item pairs. Include skewed demand, a burst of crossings, cache hits, 429s, cleanup and restart under backlog.
- [ ] Record hardware, versions, settings, dataset, warm-up, duration, repetitions and exact invocation. Report command and queue latency percentiles, evaluations and deliveries per second, peak worker concurrency, SQLite write latency and busy errors, database and WAL growth before and after retention, Redis memory, ESI requests by category and restart time to drain. Estimate steady-state disk needs from measured row rates and retention, including backups.
- [ ] Compare request demand against documented ESI budgets with pagination, expiry and conditional responses. Verify bounded concurrency, shared polling, backpressure and freshness. Report sustainable cadence and bottlenecks. Treat simulated capacity as an engineering target. Record any unmet target and mitigation without bypassing upstream limits.
- [ ] Publish results in [testing](../../development/testing.md) and resource guidance in [deployment](../../operations/deployment.md). Reconcile stale worker, persistence and alert entries in [acceptance criteria](../../product/acceptance-criteria.md) with test evidence. Update ADR implementation statuses and project status. Separate automated, live, blocked and unrun checks.

Run the repository gates with test Redis configured, plus the Compose, recovery and load drills above.

```sh
cargo fmt --all -- --check
cargo clippy --workspace --all-targets --all-features -- -D warnings
cargo test --workspace --all-features
cargo build --workspace --release --locked
bash scripts/check-docs.sh
```

Record commands and outcomes against the tested revision. Review the actual changes for security, correctness and specification coverage. Fix findings and rerun affected checks. Keep unmet criteria visible with explicit blockers for Phase 8.
