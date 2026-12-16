# Phase 8 — Final review and release Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

Planned on 2026-12-16 after [PR #8](https://github.com/kaije5/eve-discord/pull/8) merged at `ac7bbe2`. No Phase 8 result is claimed here.

**Goal:** Close the last MVP capability gap (account deletion), fix the deferred defects that are safe to fix, review the whole system against its ADRs and the master prompt, and prepare a release candidate. Every check that needs live credentials stays listed as blocked, not passed.

**Architecture:** Account deletion crosses the accounts and market-alerts modules. Modules may not import each other (ADR 0003), so deletion goes through a new `kernel` port, `UserDataEraser`, implemented by market-alerts and called by the accounts service, the same composition-root pattern as `ActiveAlertCount` (ADR 0022). The reviews produce one findings document; Important findings are fixed with tests in this phase.

**Tech Stack:** Rust workspace, SQLx with SQLite, Redis Streams, Poise and Serenity, Docker Compose.

**Spec:** [master prompt](../../product/master-prompt.md) §28 Phase 8 and §§8, 17–20, 30; [approved design](../specs/2026-12-14-eve-companion-mvp-design.md); [ADRs](../../adr/); [data retention](../../security/data-retention.md) (open items for Phase 8).

## Global Constraints

- Modules depend only on `kernel` and platform crates, never on each other.
- Verify ownership in every interaction callback; never trust a component ID as proof.
- Secrets never appear in logs, `Debug`, errors, fixtures or docs.
- No `unwrap()` or `expect()` in production paths without a justifying comment.
- Never edit an applied migration; add a new one.
- Never mark a test as passing that was not run. Live Discord, EVE SSO and real-credential checks are listed as blocked.
- No release tag, GitHub release or push to `main` without the owner's confirmation.

## Review Focus

1. Deletion while a notification for the user is `sending`: the delivery worker must end without error and without a retry loop when its event row is gone. Test in Task 2.
2. Deletion racing a market evaluation that is about to insert a crossing for one of the user's alerts: no orphan event remains. Test in Task 2.
3. A crash between the alert erase and the account erase: running the deletion again finishes it. Test in Task 3.
4. Another user pressing the confirmation button: refused, nothing deleted. Test in Task 4.
5. A shared market held by another user's alert keeps being collected after the deleting user's holds are released. Test in Task 2.

---

### Task 1: ADR 0025 and the `UserDataEraser` port

**Files:**
- Create: `docs/adr/0025-account-deletion-across-modules.md`
- Modify: `crates/kernel/src/ports.rs`, `crates/kernel/src/lib.rs` (re-export)

**Interfaces:**
- Produces:
```rust
/// Removes everything one module stores about a Discord user. Idempotent: erasing an unknown or
/// already erased user returns 0. Implemented by modules that store per-user data.
pub trait UserDataEraser: Send + Sync {
    /// Module name for logs, e.g. "market-alerts".
    fn module(&self) -> &'static str;
    /// Returns how many rows the module removed.
    fn erase_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, PortError>>;
}
```

- [ ] **Step 1:** Write ADR 0025 (status Accepted). Decision: `/eve-delete-account` with a confirmation; the accounts service runs every registered eraser, then deletes its own rows, then runs the erasers once more to catch rows created during the deletion. No cross-module transaction; each step is idempotent and the command can be repeated. Alternatives: one SQL transaction across module tables from the composition root (breaks ADR 0003 ownership), an outbox-driven deletion job (more moving parts, no stronger guarantee). Consequences: a message already handed to Discord may still arrive; backups keep data until they expire (no backup purge).
- [ ] **Step 2:** Add the trait and a kernel test that calls a stub eraser behind `Arc<dyn UserDataEraser>`. Run `cargo test -p kernel`. Expected: pass.
- [ ] **Step 3:** Commit `Add the UserDataEraser port and ADR 0025`.

### Task 2: market-alerts eraser

**Files:**
- Create: `modules/market-alerts/src/erase.rs`
- Modify: `modules/market-alerts/src/lib.rs`, `modules/market-alerts/src/store.rs`
- Test: `modules/market-alerts/src/tests.rs`

**Interfaces:**
- Consumes: `kernel::UserDataEraser`, `kernel::MarketDemand`, `holder_key`.
- Produces: `pub struct AlertEraser`, `AlertEraser::new(db: Database, demand: Arc<dyn MarketDemand>, clock: Arc<dyn Clock>) -> Self`, `impl UserDataEraser for AlertEraser` with `module() == "market-alerts"`.

Algorithm (each transaction `BEGIN IMMEDIATE`):
1. Tx 1: set `status = 'deleted'`, `version = version + 1`, `updated_at = now` for every alert of the owner; read their `demand_key`s. Raising the version makes an in-flight evaluation's guarded write fail.
2. Release `holder_key(demand_key)` for each, outside any transaction.
3. Tx 2: delete `market_alerts_notifications` of the owner's events, then `market_alerts_events` and `market_alerts_alerts` where `owner_id = U`. Return the row count.

- [ ] **Step 1:** Write failing tests in `tests.rs`:
  - `erase_user_removes_alerts_events_and_notifications_of_only_that_user` — two users with alerts, crossings and notification rows; after erase, user 1 has 0 rows in the three tables, user 2 keeps all of theirs; return value equals rows removed.
  - `erase_user_is_idempotent` — second call returns 0.
  - `erase_user_releases_holds_but_shared_market_stays_held` — both users alert on one market; after erasing user 1, the market's holder set is exactly user 2's holder.
  - `evaluation_started_before_erase_leaves_no_orphan_event` — read the alert for evaluation, erase, then apply the evaluation write; assert no event row exists for user 1.
  - `delivery_of_an_erased_event_ends_without_retry` — queue a `SendNotification` for user 1's event, erase, run the worker; result is success (not retry), the sink received nothing.
- [ ] **Step 2:** Run `cargo test -p market-alerts erase`. Expected: compile failure on `AlertEraser`; the delivery test may already pass, record which.
- [ ] **Step 3:** Implement `erase.rs` per the algorithm, with store helpers `mark_owner_deleted(conn, owner, now) -> Vec<String>` and `delete_owner(conn, owner) -> u64`. Fix delivery if its test fails.
- [ ] **Step 4:** Run `cargo test -p market-alerts --all-features`. Expected: all pass.
- [ ] **Step 5:** Commit `Erase a user's alerts, crossings and holds`.

### Task 3: accounts deletion

**Files:**
- Modify: `modules/accounts/src/ports.rs`, `modules/accounts/src/sqlite.rs`, `modules/accounts/src/service.rs`, `modules/accounts/src/testkit.rs`, `apps/companion/src/wiring.rs`

**Interfaces:**
- Consumes: `kernel::UserDataEraser`, `AlertEraser` (wiring only).
- Produces: `AccountStore::delete_user(&self, user) -> Reply<'_, u64>` (characters then user row, one transaction); `AccountsService::new(..., erasers: Vec<Arc<dyn UserDataEraser>>, ...)`; `AccountsService::delete_account(&self, user) -> Result<u64, AccountsError>` returning total rows removed.

- [ ] **Step 1:** Failing tests:
  - sqlite: `delete_user_removes_characters_and_user_row_only_for_that_user`, `delete_user_is_idempotent`.
  - service: `delete_account_runs_erasers_before_and_after_own_rows` (a recording eraser sees two calls; the user row is gone between them), `delete_account_keeps_account_when_an_eraser_fails` (failing eraser gives an error with the port's category; the user row remains), `repeating_delete_after_a_failure_finishes`.
- [ ] **Step 2:** Run `cargo test -p accounts delete`. Expected: compile failure.
- [ ] **Step 3:** Implement. Wire `AlertEraser` into `accounts_service` in `wiring.rs` next to `AlertCounter`; it needs the market `SubscriptionService` as `MarketDemand`, so build accounts after market services if needed.
- [ ] **Step 4:** Run `cargo test -p accounts -p companion --all-features`. Expected: pass.
- [ ] **Step 5:** Commit `Delete a user's account through every module eraser`.

### Task 4: `/eve-delete-account` command, end-to-end test and docs

**Files:**
- Modify: `modules/accounts/src/discord/{commands,render,custom_id}.rs`, `docs/security/data-retention.md`, `docs/product/acceptance-criteria.md`, the doc that lists commands
- Test: `modules/accounts/src/discord/*` unit tests, `apps/companion/tests/operations_e2e.rs`

- [ ] **Step 1:** Failing tests: the command list contains `eve-delete-account`; the confirm and cancel actions round-trip through the custom ID and are refused for a different user (existing owner check); the render text states what is removed, that shared market data and backups (until expiry) remain, and contains no internals. E2E `account_deletion_removes_user_data_and_stops_collection`: user 1 with a link, consent and two alerts (one market shared with user 2) plus a pending notification; run `delete_account`; user 1's account, alert, event and notification rows are gone, user 2 is untouched, user 1's exclusive market loses its holder, and the pending delivery job completes without sending.
- [ ] **Step 2:** Run them; expect failures for the missing command and action.
- [ ] **Step 3:** Implement the command following `eve_logout` (ephemeral confirmation, owner-checked buttons, actionable error text).
- [ ] **Step 4:** Run `cargo test --workspace --all-features`. Expected: pass.
- [ ] **Step 5:** Replace "Account deletion (not implemented)" in `data-retention.md` with the implemented behavior, the remaining limits (messages already sent by Discord, backups until expiry) and the operator fallback. Run `bash scripts/check-docs.sh`. Commit `Add /eve-delete-account`.

### Task 5: deferred Phase 1 defects

**Files:** `Dockerfile`, `compose.yaml`, `apps/companion/src/{main,runtime}.rs`, `docs/operations/deployment.md`, `docs/project-status.md`

For each item, fix with a failing-first test where testable, or record why it stays:
- [ ] Image `HEALTHCHECK` hard-codes 8080: make the port follow configuration or document the constraint; the Compose healthcheck must match.
- [ ] Shutdown timeout (30 s) vs stop timeout: set Compose `stop_grace_period` above the shutdown timeout.
- [ ] A second SIGTERM or Ctrl-C forces exit.
- [ ] Fatal startup errors only via `eprintln!`: also emit a structured `error` log when logging is initialized.
- [ ] `deployment.md` writable claim: make the doc and the Dockerfile agree.
- [ ] `.env` half-loading and parent-directory search; `APP__ENVIRONMENT` case: fix or keep, with the reason recorded.
- [ ] Run affected tests; commit `Fix deferred Phase 1 defects`.

### Task 6: release reviews

**Files:**
- Create: `docs/development/release-review.md`
- Modify: code and docs where findings are fixed

Review the actual code, not summaries. One section per master-prompt review item, each with scope, method, findings (`Important`, `Minor`) with file and line, and resolution:
- [ ] Architecture against ADRs 0001–0025: dependency graph (`cargo tree`, module imports), boundary violations, ADR statuses.
- [ ] Security: secrets in `Debug` and logs, OAuth state, interaction ownership checks, `cargo audit`, container user and permissions.
- [ ] Code quality: `unwrap`/`expect` in production paths, error typing, dead code.
- [ ] Database: migrations, indexes for hot queries, transactions held across network calls, ISK and time types.
- [ ] Worker reliability: typed jobs, timeouts, idempotency keys, concurrency limits, retry classification.
- [ ] Discord compliance: intents, ephemeral responses, rate limits, `50278`/`50007` never retried, interaction deadlines.
- [ ] ESI compliance: `User-Agent`, `X-Compatibility-Date`, error and rate budgets, cache expiry, shared polling.
- [ ] Documentation: `check-docs.sh`, stale statuses, one document per concern.
- [ ] Fix each Important finding with a failing-first test; record minors. Commit per fix.

### Task 7: final verification and release preparation

**Files:** `CHANGELOG.md`, `docs/project-status.md`, `docs/product/acceptance-criteria.md`, `docs/operations/release.md` (create if absent)

- [ ] Run all gates with `REDIS_URL` set and record exact outcomes against the commit:
```sh
cargo fmt --all -- --check
cargo clippy --workspace --all-targets --all-features -- -D warnings
cargo test --workspace --all-features
cargo build --workspace --release --locked
bash scripts/check-docs.sh
cargo audit
cargo tree -d
bash scripts/compose-smoke.sh
```
- [ ] Write the release checklist: version `0.1.0`, the gate list, the live checks that must pass before a public release (the Phase 3, 5 and 6 live lists), deployment and rollback steps.
- [ ] Update CHANGELOG, project status (Phase 8 state, blocked live items, remaining defects) and acceptance criteria with test evidence.
- [ ] Open a PR. Do not tag or release without the owner's confirmation.
