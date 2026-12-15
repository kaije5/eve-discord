# Phase 5: Alert engine

Implement the alert engine described in master prompt sections 8–10 and the approved MVP design. Follow the repository's failing-test-first workflow for each task. Phase 6 owns delivery; Phase 5 must durably record trigger and suppression decisions without attempting delivery.

## Tasks

1. Define the alert domain in `modules/market-alerts`, independent of infrastructure. Cover absolute and percentage thresholds with exact arithmetic, inclusive comparisons, both directions, valid historical periods, repeat and one-time alerts, and region, NPC-station and location scopes. Test invalid and overflowing inputs, exact boundaries and missing baselines.
2. Implement the deterministic state machine. Test first observations, sustained conditions, clear and re-entry, cooldown suppression, optional hysteresis, one-time completion, missing or stale prices, and older or duplicate observations. Specify cooldown and hysteresis behavior in `docs/architecture/alert-engine.md` consistently with ADR 0010 and the approved design.
3. Add a new shared SQLx migration for prefixed alert configuration, evaluation state and durable events. Implement owner-scoped management and concurrency-safe transactions. Tests must cover concurrent evaluation, retry deduplication, rollback, persistence across restart and ownership checks. Keep event creation, state changes and notification outbox or suppression records atomic.
4. Integrate market demand with alert lifecycle: creation and resume acquire demand; pause, delete and completion release it. Ensure crashes and retries cannot leave the demand count inconsistent with active alerts, including failure between alert persistence and the existing independently transactional `MarketDemand` calls. Test reconciliation and concurrent changes; preserve other modules' market demand.
5. Consume both `MarketSnapshotUpdated` and `MarketBaselineUpdated` on `jobs:alerts:evaluate`, read prices and regional baselines via kernel ports, and turn on collector event publishing only once both handlers are registered. Verify baseline changes can trigger reevaluation even when the order observation timestamp is unchanged, and older snapshots cannot reverse newer state.
6. Add private Discord commands for creating both alert types and listing, pausing, resuming and deleting the requesting user's alerts. Validate item, region, location, percentage and money inputs; include scope, regional-baseline disclosure, freshness and delivery status in list output, with pagination. Wire the active-alert count into account screens.
7. Add end-to-end coverage using mocked ESI and Discord boundaries with real SQLite and Redis: create an alert, collect shared data, evaluate and persist one event despite retries, then pause or delete and verify collection demand. Exercise missing and stale data and authorization failures.
8. Update the authoritative alert, command, architecture and status documents. Run `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`; report any checks or live validations not run.

## Integration risks to resolve during implementation

- `MarketDemand::acquire` and `release` each commit their own transaction. A naive call before or after an alert transaction can leak or lose demand after a crash. The implementation needs an idempotent, recoverable ownership mechanism across the kernel boundary, not a best-effort counter update.
- Snapshot events carry `observed_at`, while baseline events carry `utc_day`. An ordering key based solely on snapshot time would incorrectly discard a changed baseline; duplicate detection and ordering must account for both inputs.
- The approved design requires recording events even without notification consent, with a durable suppression decision and no later burst. ADR 0010's shorter wording about consent must be interpreted alongside design section 10 and clarified in the authoritative documentation.

## Progress (2026-12-15)
All eight tasks are implemented on branch `chore/plan-next-work`; see `docs/project-status.md` for evidence and what is not verified.
1. Domain: `modules/market-alerts/src/domain.rs` (thresholds, exact deviation, phases, cooldown, hysteresis, property tests).
2. State machine documented in `docs/architecture/alert-engine.md`; ADR 0010 consent wording clarified there.
3. Migration `0007_market_alerts.sql`; owner-scoped store and service; version compare-and-set and unique event keys; event, state and completion in one transaction.
4. Demand: risk resolved by idempotent holders (ADR 0021, migration `0006`) plus status re-read sync and start-up `replace_holds` reconcile.
5. Evaluation on `jobs:alerts:evaluate` for `MarketSnapshotUpdated`, `MarketBaselineUpdated` and `EvaluateMarketAlerts`; events are triggers, the latest data is read; older observations rejected by `last_observed_at`, same-time observations re-evaluated so a new baseline counts. Collector events turned on in the composition root.
6. Commands in `modules/market-alerts/src/discord`; shared command data and ports (ADR 0022); active-alert count wired into `/eve-profile`.
7. `apps/companion/tests/alerts_e2e.rs`.
8. Documents updated; all checks run.
