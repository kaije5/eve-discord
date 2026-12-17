# Wormhole operations · delivery backlog

**Planning baseline `f972738`, 2026-12-16.** Use the [roadmap](../../product/expansion-roadmap.md) for priorities. These are proposed implementation slices, not authorization to deploy, spend ISK, connect a map or add OAuth scopes. Review the current branch and [status](../../project-status.md) first. Do not merge the older expansion branch over Phase 9 monitoring.

**Sequence update (2026-12-17):** W labels and release letters below are retained for reference only. Use P01–P10 before C01–C06. W01 is P01; do not jump to W02. At C02 reuse P05 personal freight with explicitly shared requests before adding buyback. W04 waits for map approval, not vice versa.

## Build one workflow, not ten separate databases

Discord interactions and web routes resolve the actor independently, then call the same service. Each module owns its records. Cross-module requests use kernel ports, and committed changes publish through the transactional outbox. The overview reads authorized summaries, never a second copy of the authoritative states. Every action validates organization, resource, role, current version and idempotency key. A notification alone cannot advance work.

| Record owner | What others may use | What they cannot infer |
|---|---|---|
| Organizations | Membership, resource grants, current eligibility | Corp membership alone never grants map access or wallet permissions. |
| Intelligence | Versioned route reference, observed conditions, withdrawal | An exit is not a guarantee or dispatch authorization. |
| Operations | Task, assignee, status, restricted source reference | Closing a task does not transfer stock or money. |
| Marketplace | Open quantity, match, confirmed local handoff | A listing is not owned inventory or a firm buyback offer. |
| Buyback and inventory | Verified purchase, lot, reserved quantity and movements | A quote creates no inventory. No miner claim survives a completed purchase. |
| Fleet | Versioned split and confirmed payments | Participation is not automatic payment. |
| Freight and procurement | Run, leg, manifest, custody evidence and approvals | Delivery is not sale. A shopping list is not budget approval. |
| Supply and reporting | Shortfall, proposed demand and reconciled aggregates | Missing data is not zero. Unrealized margin is not profit. |

## Release A · shared work

- [ ] **W01a — access.** Review [web entry and session policy](../specs/2026-12-16-platform-expansion-design.md), then run the [web foundation plan](2026-12-16-w01-web-foundation.md). Bot-only mode remains supported. Keep the monitoring router private and separate.
- [ ] **W01b — personal view.** Extend `modules/accounts`, `modules/market-alerts` and `apps/web` via existing services. List characters, show alert freshness and edit preferences. First prove an unauthorized alert ID cannot be read or changed; then test a valid edit across adapters and disabled DMs.
- [ ] **W02 — organizations.** Introduce membership and resource grants, guild binding, configurable home and role audit. Start with one pilot org but run isolation tests with two. Decide alt enrollment and refresh policy. Test a revoked member using a cached page or delayed button. Deny stale authorization; escalate outstanding obligations for review.
- [ ] **W03 — operations.** Start with a manual scout request. Implement create → claim → submit → verify, plus release, reassign, cancel and reopen with history. Web board and private Discord actions use one versioned task ID. Test concurrent claim, duplicate submit, expiry and officer override. No financial automation. Pilot value is visible even if Wanderer access is delayed.

## Release B · useful exit pilot

- [ ] **W04a — map preflight and snapshot.** Run the [Wanderer checklist](../../integrations/wanderer.md). Require admin approval and an audience rule. Observe silently first. Prove a partial response cannot replace a complete graph.
- [ ] **W04b — watch and verify.** Start with one highsec-to-Jita watch. A qualifying route offers a permissioned **Verify exit** task with a stable source reference. Link an existing active check rather than opening one per subscriber. Record observation separately from sync. Test route removal before claim and after assignment. Fail closed if data or access expires.
- [ ] **W04c — pilot review.** Compare with actual scout reports. Assess scheduled refresh before adopting SSE. Add alternate destinations, stranded-character watches with manual destination entry, new home signatures and EOL changes only after the basic watch is trusted. Do not require tracking live character positions.

## Release C · local economy and fleet accounting

- [ ] **W05 — match locally first.** Enter type, quantity, unit price, location and expiry. Match compatible buy/sell orders within one org. Accept a proposed quantity once, show the remainder, and record manual item exchange confirmation. Test concurrent reservations, cancellation, stale quotes, double submission and expiry with an unresolved contract. Only explicitly requested outstanding needs can become import candidates.
- [ ] **W06a — appraisal.** Follow the [financial design](../specs/2026-12-16-platform-expansion-design.md). Evaluate `eve-master/crates/market/src/book.rs` as a source of pure logic, not a dependency on a second running service. Compare station bid depth, exact quantities, volume and fresh timestamps; never extrapolate an incomplete book.
- [ ] **W06b — manual buyback.** Decide buyer custody, limits, margin, retention and review authority before offers. Reserve once, check private item exchange at home, record paid purchase and create a stock lot exactly once. Reconcile unresolved expiry rather than silently freeing money. Provide purchase register and fund pause.
- [ ] **W06c — optional evidence.** Only after credential-retention review, add authorized buyer contract reads, complete pagination, mismatch handling and reconciliation. Test double import of manual history and denial of scope. Preserve manual review during outages. Never accept contracts on behalf of a player.
- [ ] **W07 — fleet sessions.** Start with manual attendance, loot paste, custody, expenses and editable split rules. Add opt-in authorized roster snapshots only after access review. Lock a version before payout, track manual confirmations and issue adjustments rather than rewriting history. Test alts, late entry, ties, zero shares and partial payment. Separate unsold appraisal from distributable cash.

## Release D · round trips and replenishment

- [ ] **W08 — freight.** Reconcile owned lots, reserve capacity and value exposure per leg, then offer a sanitized run. One claim assigns the manifest. Add explicitly approved return purchases against a separate budget. Recheck route, role and availability before dispatch. Record pickup, custody, delivery, loss, sales, fees and net proceeds separately. Test overload, cancellation after pickup and route withdrawal mid-run; require manual replanning. No automatic movement or trades.
- [ ] **W09 — supply.** Start with a dated manual stock count and thresholds. Add permissioned asset and structure reads, fuel outlook, service status and timers where verified. Deduct confirmed incoming supply from proposed shortages, not from on-hand stock. Test partial pages, repeated sync and a lost shipment. Offer a local request before an import. Require approval before committing funds.
- [ ] **W10 — close the loop.** Add opt-in PI forecasts and internal matching, verified contribution evidence and a finance view of realized sales, taxes, costs and losses. Test withdrawal of sharing consent, duplicate scout credit and reconciliation to records. No rewards without configured policy and human review. Add guild summaries only if redaction and channel permissions pass independent tests.

## Gates for every milestone

1. Write a short test-first plan against the current tree with exact targets, exclusions, permissions, migration and rollback. Follow `AGENTS.md`. Run each failing test before implementing its behavior. Test the service and both adapters. Use clocks, not sleeps.
2. Add forward-only SQLx migrations if needed. Keep SQLite authoritative. Verify recovery with an empty Redis, replayed jobs and duplicate button clicks. No network calls inside transactions. Protect secrets and minimize retained intelligence.
3. Run `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh` for implementation. Include pinned frontend clean build, type, keyboard and browser checks once added. Record what actually ran and outstanding live checks.
4. Enable only for the pilot audience after review. Roll back by disabling new writes, stopping relevant jobs and revoking integration access. Preserve purchases, custody, financial history and a manual resolution path. Test backup/restore, access isolation and production load before general rollout. Keep existing MVP release criteria separate.
