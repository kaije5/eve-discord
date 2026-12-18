# P04 · Obligations Implementation Plan

**Goal:** A workspace sees the contracts it owes or is owed (ESI character contracts through the P02 grant, plus manual entries), with an honest appraisal of item exchanges, the volume of sealed couriers, deadlines, private reminders and a manual-review step after a contract settles. No transfer, payment or stock change is ever made automatically.

**Architecture:** New `modules/contracts` owns obligations, their items, acceptance evidence, review acknowledgements and reminders. It registers a second production `SyncSource` (feature `contracts`, scope `esi-contracts.read_character_contracts.v1`) with the P02 runner. It consumes three new `kernel` ports (`MarketDepth`, `AssetObservations`, `WorkspaceDiscord`) and the existing `MarketDemand`, `NotificationSink` and `NotificationPolicy`. It never imports another module. Market data gains bounded price ladders per location so an appraisal can walk order depth instead of reusing the single best price.

**Spec:** [Personal modules · P04](../specs/2026-12-17-personal-modules.md), [ADR 0028](../../adr/0028-web-first-workspaces-and-eve-sign-in.md), [ADR 0029](../../adr/0029-credential-retention-and-grants-module.md), [ADR 0030](../../adr/0030-inventory-and-reservations.md). Delivery order: [personal-first plan](2026-12-17-personal-first.md) (P04 line and Release 1 rehearsal steps 2 and 5).

## Global constraints

- Modules depend on `kernel` and platform crates only; `apps/companion/src/wiring.rs` connects ports.
- Migrations take the next free numbers (`0020_market_data_depth.sql`, `0021_contracts.sql`); another thread (P05) also adds one, so expect to renumber on rebase. Tables prefixed `contracts_` (and `market_data_snapshot_levels` for market data). Every `contracts_` row carries `workspace_id` with `ON DELETE CASCADE` to `accounts_workspaces` (the ADR 0030 exception). ISK in integer hundredths, timestamps UTC milliseconds, injected `Clock`, no network call inside a transaction.
- Guarded writes: manual obligations and review acknowledgements carry an expected `version`; reminders are unique per obligation, deadline and threshold.
- Scope requested: only `esi-contracts.read_character_contracts.v1`. No corporation contracts, no wallet.
- No cargo, contract contents, tokens or routes in logs or metric labels. Typed errors; no `unwrap`/`expect` in production code.
- Every slice: failing test first and seen failing for the stated reason, minimum code, then fmt, clippy `-D warnings` and the slice's tests. One commit per slice.

## Decisions made here (recorded in ADR 0031)

- **Perspective.** ESI terms are the issuer's: the issuer receives `price` and pays `reward`. For the issuer `isk_in = price`, `isk_out = reward`, included items are given. For an assignee or acceptor the sides swap. Courier `reward` follows the same rule; `collateral` is posted by the acceptor and is never a price or a profit.
- **Appraisal.** Items received are valued at the best bids of the contract's start location (liquidation), items given at the best asks (replacement). Both walk a price ladder level by level. A line is `priced`, `partial` (ladder shorter than the quantity, or truncated), `stale`, `no_market`, `unknown_location` or `unpriced` (blueprint copy or any singleton). The net estimate exists only when every line is fully priced from fresh data. Estimates are never confirmed payment.
- **Depth.** Market data keeps at most 10 price levels per side per location for markets in demand. Buy orders with a minimum volume above one are excluded, so bids are a lower bound. Contracts holds the markets it needs through `MarketDemand` (holder prefix `contracts:<workspace>:`), at most 100 per workspace.
- **Hidden and sealed.** An item exchange whose items ESI will not return is `hidden`: no appraisal. A courier is `sealed`: its volume is an obligation, its contents are never imported, never stock and never appraised.
- **States.** `outstanding` past its expiry shows as `expired` without waiting for ESI. An accepted courier's deadline is acceptance plus `days_to_complete`. Acceptance and completion are stored once as evidence (first sighting wins); a later contradicting sighting flags the obligation for review and never rewrites the evidence.
- **Reconciliation.** A settled contract is `awaiting_assets` until the latest asset observation of its character is not older than the completion, then `needs_review`; the player acknowledges it for the version they saw. Nothing is created in stock and no payment is recorded.
- **Reminders.** Two thresholds (24 h and 2 h before the deadline) by private Discord DM, unique per obligation, deadline and threshold, only for open obligations with a deadline in the future, only for a workspace with an attached Discord user whose notifications are allowed.
- **Switches.** `EVE_COMPANION__CONTRACTS__ENABLED` (default false; needs web), `…__IMPORTS_ENABLED` (default true; false leaves manual entries and stored data, registers no source) and `…__REMINDERS_ENABLED` (default true; false stops reminder sends and creates no rows).
- **Retention.** Imported obligations stay while the grant is active and the contract is in ESI's list; closed ones are dropped 60 days after they were last seen. Disconnect, character removal, transfer and workspace deletion purge them; manual entries leave only with the workspace.

## Exclusions

Corporation and alliance contracts, auctions and loans (listed as unsupported, not stored), wallet payment matching, automatic stock changes, Discord commands for obligations, structure name resolution, order-book depth beyond ten levels, P05 consumers of obligations.

## Recovery and rollback

`CONTRACTS__IMPORTS_ENABLED=false` stops syncing; `…__REMINDERS_ENABLED=false` stops DMs; `…__ENABLED=false` removes routes and jobs. Migrations stay applied and harmless. Disconnecting the grant purges imported rows. A failed or partial contract list keeps the previous complete data and the grant reports `stale`. Redis holds nothing for contracts. Replaying a sync or a reminder tick changes nothing.

## Expected failing tests, by slice

1. **Kernel and ESI.** `MarketDepth` object-safety; contracts page walk fails on `X-Pages` or `Last-Modified` change; item fetch maps `404` to "hidden"; token never in an error.
2. **Market depth.** Ladder merges equal prices, keeps best ten, flags truncation, drops buy orders with minimum volume; `MarketDepth` returns `UnknownLocation` for a structure, `NotCollected` without a snapshot.
3. **Appraisal.** Direction (issuer vs acceptor swap bids and asks), partial depth, truncated ladder, stale quote, unknown location, blueprint copy and singleton unpriced, hidden and sealed give no estimate, no price is never zero.
4. **Contracts store and sync.** Idempotent double sync (no duplicate rows, items, evidence or reminders), expired outstanding, repeated acceptance evidence once, contradicting evidence flagged, vanished open contract flagged, corporation contract skipped, purge, character removal, deletion races.
5. **Manual obligations and reconciliation.** Version-guarded edits, courier needs a volume, stale asset refresh keeps `awaiting_assets`, acknowledgement for a changed version is refused.
6. **Reminders.** Thresholds once per deadline, deadline change creates a new one, no Discord user, no consent, permanent block, switch off.
7. **Companion and API.** Imports off registers no source, reminders off sends nothing, end to end through the grants runner with a mocked ESI, isolation between two workspaces, eraser.
8. **Web.** Obligations section renders states, appraisal labels and manual forms; keyboard and mobile checks.

## File map

- `crates/kernel/src/{contracts,obligation_ports}.rs` (new), `lib.rs` (two lines).
- `crates/platform-eve/src/esi/contracts.rs` (new), `esi/mod.rs`.
- `migrations/0020_market_data_depth.sql`, `modules/market-data/src/{domain,sqlite,depth}.rs`.
- `modules/contracts/src/*` (new), `modules/inventory/src/observations.rs` (new, one port impl).
- `modules/accounts/src/http/{obligations.rs,web.rs}`, `apps/companion/src/{config,wiring,runtime}.rs`, `apps/web/src/Obligations.tsx`.
- Docs: ADR 0031, architecture (database, dependency graph, domain model), web API, configuration, data retention, ESI integration, project status.
