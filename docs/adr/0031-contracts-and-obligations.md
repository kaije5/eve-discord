# ADR 0031: Contracts, obligations and appraisal

## Status
Accepted, 2026-12-18, for P04. Builds on [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (workspace ownership), [ADR 0029](0029-credential-retention-and-grants-module.md) (grants and sync sources), [ADR 0030](0030-inventory-and-reservations.md) (stock and its ports), [ADR 0021](0021-idempotent-market-demand-holders.md) (market demand holders) and [ADR 0025](0025-account-deletion-across-modules.md) (deletion across modules). No new infrastructure: SQLite holds everything, Redis holds nothing for contracts.

## Context
A player has contracts open in EVE and wants to know what they owe, what they are owed, when it is due, and what the goods are roughly worth, without the application ever touching goods or ISK. ESI describes a contract from the issuer's side (`price` goes to the issuer, `reward` is paid by the issuer), keeps `outstanding` after the expiry, hides the contents of some exchanges, and never lists a courier's cargo. Market data stored only the single best price per location, which says nothing about how much can be sold or bought at that price. A contract that settles changes the player's assets, but the application does not see assets until the next asset read.

## Decision
- A new module `modules/contracts` depends on `kernel` and platform crates only. `kernel` gains `ObligationsConsole` (the web layer's surface) and three ports implemented elsewhere: `MarketDepth` (market data), `AssetObservations` (inventory) and `WorkspaceDiscord` (accounts). It also consumes the existing `MarketDemand`, `InventoryReservations`, `NotificationSink` and `NotificationPolicy`.
- **Import through P02.** The source `contracts` (feature `contracts`, scope `esi-contracts.read_character_contracts.v1`) reads the character's contract list, every page or nothing (a changing `Last-Modified`, a missing page or more than 500 pages fails and commits nothing; the previous data stays and the grant reports `stale`). Items are read once per exchange, open ones first, at most 25 per run; the rest follow on later runs. Corporation, auction, loan and unknown-status contracts are skipped and counted, never stored.
- **Perspective.** Terms are the issuer's. For the issuer `isk_in = price` and `isk_out = reward` and the included items are given; an assignee or acceptor swaps both. Courier `collateral` is posted by the acceptor and is never a price or a profit. A contract the character merely sees is not an obligation of theirs.
- **Appraisal.** Items received are valued at buy orders (liquidation), items given at sell orders (replacement), walking a price ladder level by level at the contract's start location. A line is `priced`, `partial` (the ladder is shorter than the quantity), `stale`, `no_orders`, `not_collected`, `unknown_location` or `unpriced` (a blueprint copy or any singleton). A line with no price is never zero. The net estimate exists only when every line is fully priced from fresh data; it is labelled an estimate and never confirmed payment.
- **Depth.** Market data keeps at most ten price levels per side per location for markets in demand (migration `0020`). Buy orders with a minimum volume above one are left out, so bids are a lower bound. A snapshot written before depth existed answers `not_collected` instead of pretending. Contracts holds the markets of its open exchanges through `MarketDemand` (holder prefix `contracts:<workspace>:`, at most 100 per workspace) and refreshes them after every sync, edit and grant purge. A five-minute maintenance tick recomputes demand from current SQLite obligations and the clock. It repairs publication failures and releases expired demand even when imports and reminders are disabled.
- **Hidden and sealed.** An exchange whose items ESI will not return is `hidden` (404 or an empty list) and is not valued. A courier is `sealed`: its volume is an obligation, its contents are never imported, never stock and never appraised. Committed volume is the sum of accepted couriers and open manual ones; an offer nobody accepted commits nothing.
- **Expiry and phase.** `outstanding` past its expiry is shown as `expired` by the injected clock, without waiting for ESI. An accepted courier's deadline is acceptance plus `days_to_complete`, and it is `overdue` strictly after it.
- **Evidence.** Acceptance and completion are stored once, the first sighting winning. A later sighting that disagrees sets `evidence_conflict` and never rewrites the evidence. An open contract ESI no longer lists is flagged `vanished`, never dropped.
- **Reconciliation.** A settled exchange of an imported contract is `no_asset_data` when inventory has no snapshot of that character, `awaiting_assets` while the latest asset observation is older than the completion, and `needs_review` after. The player acknowledges it for the version they saw; any later change to the contract invalidates the acknowledgement. Nothing is created in stock and no payment is recorded.
- **Reminders.** A private DM 24 hours and 2 hours before the deadline of an open obligation, once per obligation, deadline and threshold (a unique row), and only the tightest threshold reached. Only to the workspace's own Discord user, after consent; a permanent failure (`50007`, `50278`) records the block and is never retried; a transient failure releases its claim and leaves the row pending for the next tick; runners claim reminders with a ten-minute lease, so two runners never send the same one; a deferred reminder is dropped when its deadline passes or a tighter threshold is reached. A job in the composition root runs it every five minutes.
- **Manual entries.** Version-guarded edits and deletion, at most 200 per workspace, title 1 to 80 characters, an exchange needs 1 to 100 known items and a start station, a courier needs a volume and no items.
- **Switches.** `CONTRACTS__ENABLED` (default false, needs web), `CONTRACTS__IMPORTS_ENABLED` (default true; false disables sync and new consent while keeping grant cleanup registered) and `CONTRACTS__REMINDERS_ENABLED` (default true; false queues and sends nothing). They are independent; the deletion hooks and the reminder handler are registered even when the module is off.
- **Ownership root.** Every `contracts_` table references `accounts_workspaces` with `ON DELETE CASCADE`, the same exception as ADR 0030.
- **Retention.** Imported contracts that are closed or finished are dropped 60 days after ESI last listed them; open ones are never dropped by age. Disconnecting the grant, removing the character and workspace deletion purge imports; manual entries leave only with the workspace.

## Alternatives
- **Reuse the best price per location for appraisal.** Simple, but a single-unit price says nothing about a thousand-unit exchange, and the product rule forbids treating it as executable depth. Rejected; bounded ladders are cheap.
- **Store every order.** Exact, and far larger than any feature needs. Rejected; ten levels per side answer the appraisal and mark where they stop.
- **Value hidden and sealed contents by guess or by the player's typed list.** Looks helpful, and produces confident wrong numbers. Rejected; they are shown as not valued.
- **Match settled contracts to asset changes automatically.** Needs a policy for partial matches, other stock movements and time. Rejected; the player reviews, the application only waits for a fresh asset read.
- **Remind through Discord slash commands or a channel.** Rejected; a private DM to the attached user is the existing consent path.
- **Per-user polling of ESI orders for appraisal.** Rejected by the architecture rule: markets are collected once per region and type and shared.

## Trade-offs
- Bids are a lower bound and ladders end at ten levels, so large exchanges show `partial` more often than a full order book would.
- Appraisal combines stacks of the same type on each side before walking the price ladder. Stock checks use the combined quantity for the same item.
- Items of a backlog of exchanges are read over several runs, so a new exchange can show "items not read yet" for up to a few runs.
- A contract ESI stops listing is flagged rather than guessed: it may have been deleted or the list cut short.
- Resolved reminder rows stay until their obligation is pruned or deleted.
- A pending reminder is skipped if its contract disappears from ESI before a retry. Discord suppresses duplicate sends with the same nonce within its short deduplication window. If Discord accepts a send and the worker cannot record that result, a later retry outside that window can send again. [Discord Create Message](https://docs.discord.com/developers/resources/message#create-message)
- Corporation contracts and wallet matching are not covered.

## Consequences
- Migrations `0020_market_data_depth.sql` and `0021_contracts.sql` (renumber on rebase when another change takes the same numbers); configuration keys `CONTRACTS__ENABLED`, `CONTRACTS__IMPORTS_ENABLED`, `CONTRACTS__REMINDERS_ENABLED`.
- The production feature registry gains `contracts`; the grants panel offers it when imports are on.
- The web API gains `/api/v1/obligations` routes ([web API](../integrations/web-api.md)). `AccountsService` gains `with_obligations` and `also_workspace_modules`.
- The shared ESI client gains the character contracts and contract items calls, under the same rate budget.
- Market data stores more per snapshot (ten levels per side per location, only for markets in demand).

## Reconsider when
Corporation contracts or wallet matching are wanted; appraisal needs more than ten levels or bids with a minimum volume; players need reminders at other times or in other channels; ESI offers contract change notifications; or the reminder or evidence tables grow enough to need pruning.
