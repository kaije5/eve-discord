# ADR 0032: Trips, capacity and custody

## Status
Accepted, 2026-12-18, for P05. Builds on [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (workspace ownership), [ADR 0030](0030-inventory-and-reservations.md) (stock and reservations) and [ADR 0025](0025-account-deletion-across-modules.md) (deletion across modules). No new infrastructure: SQLite holds everything and Redis holds nothing for trips.

## Context
A pilot hauls goods by hand: stock goes out to a market or a build site, and a shopping list comes back. The pilot needs to know whether the load fits the holds of the ships they will fly, to keep the stock they promised from being promised twice, and to say afterwards what actually moved. Collection and delivery are often confirmed in Discord, in the middle of a flight, and sometimes again on the web, so two confirmations of one step must never count twice. EVE offers no data that says which hold accepts which item, and the route through a wormhole is only known to the pilot at the moment they report the exit.

## Decision
- A new module `modules/logistics` depends on `kernel` and platform crates only. `kernel` carries the trip views, the `TripConsole` port (used by the web API and by Discord, so both show one state) and the `DiscordWorkspaces` port that finds a Discord user's workspace without creating one. The companion connects the module to inventory (reservations, stock, volumes) and to accounts.
- **Holds are declared by the pilot.** A hold has a name, a usable capacity in cubic metres (typed, never inferred from a ship) and is either general or specialised with an explicit list of accepted item types. A specialised hold accepts nothing that is not on its list. The SDE has no hold-compatibility data, so none is assumed.
- **A confirmed load needs a known volume.** A line enters a hold only if the item's SDE volume is known and non-zero and the line fits what is left of the hold on its leg. A rejection says how many units fit. Volumes are integer micro cubic metres; a figure that overflows is a rejection.
- **Two legs.** Outbound lines draw from stock; return lines are a shopping list bought at the destination. Capacity is checked per hold and per leg. Return lines carry a free-text `requirement_ref` (what the goods are for) and an optional value limit in integer ISK hundredths. A later module can fill the reference; this change does not depend on one.
- **Allocation reserves stock.** "Allocate" reserves each outbound line through `InventoryReservations` with the key `logistics:{trip}:{line}:{revision}`. Repeating it returns the same reservations, so a crash between a reservation and its row is repaired by repeating the step. A reservation that was released under a key moves the line to the next revision. Allocation saves all outbound reservations together. If a later line fails, logistics advances the earlier lines’ revisions and records their releases together. A workspace lock serializes stock mutations within the companion process. Cancellation and line removal commit their guarded changes and release requests together. Inventory releases are idempotent and can retry from SQLite after a restart.
- **An outbound line is collected all at once.** The reservation port has no partial consume and this change does not add one. To collect in parts the pilot splits the line. Return lines can be collected and delivered in parts.
- **Confirmations are absolute and checked.** A request says "collected is now T, I saw P". A line at P moves to T; a line already at T answers success and changes nothing; anything else is a conflict. A custody event is unique per line, kind and resulting total, so even a retry that raced past the check cannot write the same step twice. The Discord button carries the totals it was drawn from, so a button pressed after the same step was confirmed on the web is harmless.
- **The trip phase is derived, never stored:** draft, allocated, partly collected, in transit, partly delivered, complete, cancelled. A line added after collection does not send the trip back to draft.
- **Cancelling never frees collected goods.** It releases the reservations of lines that were not collected. Collected units stay with the pilot as open custody until each is delivered, returned to stock or marked lost. Returning goods to stock records that the pilot has them again; nothing is created in stock automatically.
- **A manual exit is a dated report** with a label, a kind (gate or wormhole) and the time it was reported. A route with recorded wormhole crossings needs a report newer than `LOGISTICS__EXIT_STALE_AFTER_MINUTES` (default 240). A stale report blocks allocation and outbound collection only. It never blocks delivery, cancellation or recording what happened.
- **Dispatch can be paused.** `LOGISTICS__DISPATCH_ENABLED=false` refuses new trips, lines and allocations. Reading, collecting, delivering, resolving custody and cancelling still work, because the goods are where they are. `LOGISTICS__ENABLED=false` removes the routes and `/eve-trips` and keeps every row and the deletion hooks.
- **Writes are guarded.** A trip carries a version; every change names the version it was based on. Every table references `accounts_workspaces` with `ON DELETE CASCADE`, every query filters on the workspace, and another workspace's id answers not found.
- **Discord** has one command, `/eve-trips`, which lists outstanding steps with buttons `trip:c|d:{line}:{from}:{to}`. A component id is never proof: the line is looked up in the clicking user's own workspace through `DiscordWorkspaces`, so another user's id answers "not found".
- **Deletion.** The module implements `WorkspaceDataEraser` and `CharacterRemovalListener`. Removing a character deletes its uncollected outbound lines (their reservations go with the character) and keeps collected goods as custody. Workspace deletion removes every trip row. The companion registers both hooks even when logistics is switched off.
- **Suggestions are read-only.** The console can list stock available at the trip's origin that fits the holds. It adds nothing by itself. The API serves the list; the web page does not show it yet.

## Alternatives
- **Infer hold compatibility from ship data or item groups.** The SDE does not record it and a wrong guess puts goods in a hold that refuses them. Rejected; the pilot lists the types.
- **Relative confirmations ("collected 20 more").** A duplicate click or a retry counts twice. Rejected in favour of totals with the total seen.
- **Add a partial consume to the reservation port.** Would let outbound lines be collected in parts, at the cost of changing ADR 0030's port and its replay rules. Deferred; splitting a line covers the need.
- **Store the phase.** A stored phase can disagree with the lines after any partial failure. Rejected; it is derived from the line totals.
- **Return collected goods to stock on cancel.** Stock is observed (synced or typed), so creating it would double count after the next sync. Rejected; custody stays open until the pilot resolves it.
- **Mapper integration for the exit.** Needs another credential or service. Rejected; a dated manual report is honest about what is known.

## Trade-offs
- The pilot types hold capacities and accepted types. That is more work than reading a ship, and it is correct.
- A whole outbound line is collected at once, so a pilot who leaves with half of a stack must split the line first.
- A route's wormhole crossings are entered by the pilot, so a missing figure means no freshness check. The page shows the report's age either way.
- Returned goods are not added to stock by this module; until the next sync or a manual entry, stock can read low.
- Custody events are never pruned.

## Consequences
- Migrations `0022_logistics.sql` and `0023_logistics_pending_releases.sql`; configuration keys `LOGISTICS__ENABLED`, `LOGISTICS__DISPATCH_ENABLED` and `LOGISTICS__EXIT_STALE_AFTER_MINUTES`.
- The web API gains `/api/v1/trips` and `/api/v1/trip-lines` routes ([web API](../integrations/web-api.md)); Discord gains `/eve-trips`.
- `AccountsService` gains `with_trips`, and logistics registers its deletion hooks through `also_workspace_modules`.
- A follow-up after P04 merges: sealed courier packages and lines driven by obligations, using `requirement_ref`.

## PostgreSQL amendment ([ADR 0033](0033-postgresql-and-checked-sql.md))
Storage is PostgreSQL after the cutover; the decisions above stand. The in-process workspace lock now only saves work: correctness across processes rests on the database. Every change to a trip takes the trip row (`SELECT ... FOR UPDATE`) first, in `bump` and in each confirmation, so the version guard holds across sessions and a second click waits, then sees the first one's result. Lock order is trip, then its lines; the erasers and the character-removal listener lock trips in id order before deleting children, and rerun the transaction on a deadlock. A collection consumes the line's reservation outside the transaction. If a cancellation commits in between, the pickup is still recorded, because the stock is already consumed; otherwise cancel releases what was not collected. Holds and lines are listed by creation order, which ids now encode (millisecond prefix, in-process counter, random suffix) because PostgreSQL has no `rowid`; migrated v4 ids tie-break arbitrarily within one millisecond. The cross-module races (last units across trips, duplicate web and Discord actions, partial delivery, cancel against collect, pending releases, account erasure) are covered by `apps/companion/tests/transport_e2e.rs`.

## Reconsider when
A hold needs rules richer than a type list; partial consumption of reservations is worth a port change; a trusted source for the exit becomes available; trips need to be shared between players; or the custody history grows large enough to need pruning.
