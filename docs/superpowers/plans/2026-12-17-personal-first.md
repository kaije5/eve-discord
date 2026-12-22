# Personal-first delivery plan · P01–P10

**Coding-agent handoff · 2026-12-17.** Start from current `main`. Read `AGENTS.md`, [project status](../../project-status.md), [roadmap](../../product/expansion-roadmap.md), [module contracts](../specs/2026-12-17-personal-modules.md) and [ADR 0027](../../adr/0027-companion-web-and-discord.md). Do not implement from the earlier P0–P4 sketch or proceed from W01 directly to W02. Phase 9 monitoring and MVP release checks remain separate.

## First change: prove who owns this page

Review direct browser sign-in versus prior bot enrollment and session policy with the owner. Then follow the [web plan](2026-12-16-w01-web-foundation.md). Begin with a failing accounts service test: two Discord IDs with the same display name, one linked character, the second user requesting the first user’s workspace. Deny without revealing the resource. Implement only the owner lookup and isolation needed, prove same-user access, then extend through web and Discord. No new ESI scopes in P01.

## Release 1 · one complete hauling trip

- [ ] **P01 — account.** Extend `modules/accounts`, `modules/market-alerts`, `apps/companion/src/{http,wiring}.rs` and proposed `apps/web`. Prove linked/unlinked views, same-user preference edits, forwarded link isolation, expired session, logout, disabled web and deleted account. Keep monitoring endpoints separate. Disable web to roll back.
- [ ] **P02 — consent.** Review [ADR 0012](../../adr/0012-oauth-credential-retention.md) first. Use accounts, `crates/platform-eve`, existing jobs and the composition root. Mock an asset grant first. Fail tests for wrong character, missing scope, concurrent refresh, rate limit, replay after disconnect, deletion during sync and key unavailability. Prove an identity-only user still receives public alerts. Stop jobs and discard credentials on rollback.
- [ ] **P03 — stock.** Proposed `modules/inventory` plus SDE volume lookup. Start with manual stock, then paged assets. Prove nested hangars/containers, inaccessible location, missing parent, partial sync and two reservations racing for the last stack. Disable new reservations without forgetting existing ones.
- [ ] **P04 — obligations.** Proposed `modules/contracts` plus market-data port. Test item-exchange price direction, partial depth, hidden items, sealed courier volume, expiration, repeated acceptance evidence and a stale asset refresh. Show manual review rather than making a transfer. Disable imports and reminders independently.
- [ ] **P05 — transport.** Proposed `modules/logistics` plus inventory reservation port. Start with a manual trip before adding sync-driven suggestions. Test partial loads, return shopping, incompatible holds, a duplicate delivery click, cancellation after pickup and a manual exit that becomes stale. Pause dispatch while retaining the manifest and custody history on rollback.

### Release 1 acceptance rehearsal

Use synthetic fixtures in tests. The owner waived the live pilot rehearsal on 2026-12-18. No corp, wallet, guild or mapper access.

1. Select the linked character. Inspect dated home inventory, reserve some for local use and allocate only surplus to the outbound leg.
2. Add a private exchange and a sealed courier obligation. Refresh both twice: no extra stock, package contents or duplicate reminder appears.
3. Set usable cargo capacity and a manually reported exit. Show a blocked load, resolve it and produce an outbound manifest and a return shopping list.
4. Confirm collection, deliver only part of the return load and refresh. Only the missing balance stays open. Repeat confirmation from Discord and verify the web view agrees.
5. Rebuild Redis and replay sync jobs. Check allocations, cargo and obligations are unchanged. Revoke a grant; show stale state without blocking manual work. Verify the second account cannot see the data. Record failures before proceeding to P06.

## Infrastructure · PostgreSQL and SQLx before P06

- [x] Merge P04 and P05 and reconcile migrations through 0023.
- [x] Before changing storage, document the decision in [ADR 0033](../../adr/0033-postgresql-and-checked-sql.md) superseding [ADR 0004](../../adr/0004-sqlite-source-of-truth.md). Cover concurrency, data transfer and rollback.
- [ ] Port the schema and repositories to PostgreSQL. Convert eligible static queries to SQLx compile-time checked macros, verify offline metadata in CI and test dynamic queries separately.
- [ ] Update deployment, monitoring and recovery tooling. Verify migrated data, backup restoration and rollback. Test concurrent reservations, duplicate deliveries and outbox replay.
- [ ] Complete the [migration assignments and cutover checks](2026-12-18-postgresql.md) before starting P06.

## Release 2 · produce and replenish

- [ ] **P06 — colonies.** [Plan](2026-12-22-p06-colonies.md). `modules/colonies`. Test an expiring extractor, restart, unrouted input, uncertain storage and a repeated pickup. Confirm forecasts cannot be allocated. Stop reminder jobs without losing confirmed movements.
- [ ] **P07 — industry.** Proposed `modules/industry`. Validate BPC run limits, material rounding, missing fees, simultaneous builds and finished-but-undelivered jobs. Compare with an in-game preview. Freeze new plans without freeing installed inputs.
- [ ] **P08 — planner.** ([Plan](2026-12-22-p08-planner.md), [ADR 0037](../../adr/0037-production-planner.md).) Proposed `modules/planning`. Start with one product requiring a PI input and a purchased input. Prove one pickup and one shopping requirement, not two imports. Simulate a missed pickup, replan explicitly, reconcile the return trip, consume inputs once and export only delivered surplus. Replay events, edit the goal and verify no committed trip was silently cancelled. Disable suggestions independently.

## Release 3 · explain the economics

- [ ] **P09 — finance.** ([Plan](2026-12-22-p09-finance.md), [ADR 0036](../../adr/0036-finance.md).) Proposed `modules/finance`. Prove manual-only operation, duplicate journal/transaction handling, partial sale, transfers, unknown cost basis and revoked wallet consent. Reconcile one actual sale with fees before presenting a realized result. Stop imports separately from manual records.
- [ ] **P10 — recommendations.** Start with a read-only planning projection. Compare a combined trip with separate trips under the same constraints. Test stale prices, excessive exposure, dismissal, changed demand and double acceptance. Disable recommendations without affecting existing plans.

## Gates for every change

Before each slice, inspect the current tree, write a failing test and document expected failure, migration, dependencies, exclusions and recovery. Use new SQLx migrations, module-owned tables, user erasers, guarded writes and injected clocks. Review pure logic in `eve-master/crates/{market,routing,industry,industry-data,planner}` for compatible units, assumptions and tests before reuse; no second live service. Keep any imported logic under Companion tests.

Run `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh` for implementation. Add pinned frontend clean-install, type, unit, browser and release-build commands at P01. Check mobile, keyboard, disabled DMs, outage recovery, account deletion and authorization. Record actual evidence and open live checks in project status; no real credentials in CI.

**Promotion gate:** demonstrate the full workflow with a second isolated personal account before enabling C01. In C02 publish a single opt-in sanitized request; let a hauler claim it without exposing the source workspace. Follow the [second-stage mapping](../../product/expansion-roadmap.md), not the legacy release letters.
