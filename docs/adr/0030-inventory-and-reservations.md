# ADR 0030: Inventory, availability and reservations

## Status
Accepted, 2026-12-18, for P03. Builds on [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (workspace ownership), [ADR 0029](0029-credential-retention-and-grants-module.md) (grants and sync sources) and [ADR 0025](0025-account-deletion-across-modules.md) (deletion across modules). No new infrastructure: SQLite holds everything, Redis holds nothing for inventory.

## Context
Later modules (P05 production planning) must know how much of an item a player can actually use, and must be able to hold stock for a job without two jobs promising the same last stack. ESI returns assets as a flat list in which every row points at a parent: a station, a solar system, or another row (a hangar container, a ship, a fitted module). Some of that stock cannot be used (fitted modules, cargo in a ship, items in asset safety), some rows point at parents the list does not contain (a structure the character may not read), and a list can be inconsistent when it changes between pages. The player also keeps stock ESI cannot see, and wants to keep some stock back.

## Decision
- A new module `modules/inventory` depends on `kernel` and platform crates only. `kernel` carries the ports: `InventoryReservations` (the only surface other modules use), `StockConsole` (web API) and `TypeVolumes` (implemented by the market catalog, so inventory never reads another module's tables).
- **Assets are synced through the P02 grant platform** as the source `assets`, feature `assets`, scope `esi-assets.read_assets.v1`, hourly. A sync reads every page or fails: a page set with a `Last-Modified` that changes, a missing page or more than 500 pages is an error and commits nothing. The previous complete snapshot stays and the grant reports `stale`.
- **Only aggregates are stored.** The resolver walks parent links in memory (depth limit 24, cycle safe) and the store keeps one row per snapshot, root location, root kind and type, with five counts: `eligible`, `assembled`, `fitted`, `hold`, `non_transferable` and `unresolved`. Individual items are not stored. A snapshot is replaced in one transaction; the current and the previous snapshot are kept so the page can show the change.
- **Categories come from `location_flag` and the ancestors.** Eligible: `Hangar`, `Unlocked`, `Locked`. An assembled singleton in a hangar is `assembled`. Slot flags are `fitted`. Cargo, bays and `Specialized*` holds are `hold`. `Deliveries`, `AssetSafety` and similar are `non_transferable`. An unknown flag, a missing parent, a cycle or a depth over the limit is `unresolved` and is never counted as available. A restriction of an ancestor (a ship's hold) carries down to its contents; `assembled` does not.
- **Locations.** The root of a chain is a station, a solar system, "other" (a structure) or missing. No structure scope is requested ([ADR 0012](0012-oauth-credential-retention.md) minimal scopes): structures keep their id and take a private alias the player types. NPC station names come from the SDE.
- **Availability** per group (source, root location, type): `available = max(0, eligible − min(reserved, eligible) − floor_share)`; `deficit = max(0, reserved − eligible)`. A floor is per type for the workspace and is taken from the group with the most free units first. A reservation names exactly one group. Manual stock is its own source and is never merged with synced groups, so no automatic matching can double-count.
- **Reservations** are atomic: one `BEGIN IMMEDIATE` transaction checks availability and inserts, so two requests for the last stack cannot both win. They are idempotent per workspace and key with a stored digest of the request (a replay returns the same reservation, a different request under the same key is `Conflict`). States are `active`, `released`, `consumed`; a transition from the wrong state is `WrongState`. A consumed reservation keeps counting while the group's latest observation (a snapshot commit or a manual update) is not later than the consume time (`at >= observed`, so a shared millisecond still counts), so units already spent are not offered again before the next sync sees them gone. A group that the latest snapshot no longer contains holds no stock; it is observed as of its character's latest snapshot, so its consumed units stop counting and leave no false shortfall (a group with no snapshot at all, or manual stock that was deleted, has nothing pending). Reservations can be switched off (`INVENTORY__RESERVATIONS_ENABLED`); the port then answers `Disabled`.
- **Manual stock** has a version for guarded writes, an author and a time. **Aliases** and **floors** are per workspace.
- **Ownership root.** Every inventory table references `accounts_workspaces` with `ON DELETE CASCADE` (an exception to "no foreign key into another module's tables": the workspace is the platform's ownership root, [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md)). A stock request that passed its session check and then races with account deletion fails inside its own transaction (`NotFound`), and deleting the workspace row removes the stock even if no eraser runs.
- **Consistent reads.** The overview and `available` read stock, holds, floors, names and aliases in one read transaction, so `eligible` and `available` always come from the same database state.
- **Deletion.** The module implements `WorkspaceDataEraser` and `CharacterRemovalListener`. Removing a character deletes its snapshots and its reservations; disconnecting a grant purges its snapshots only. Workspace deletion removes every inventory table row of the workspace. The accounts module runs these hooks whether or not grants are on, and the companion registers them even when inventory is switched off, because stock saved earlier must still go.
- **Volume** is stored as integer micro cubic metres (nullable) in `market_data_types`, filled by the SDE import (migration `0018` clears the import marker so the next start re-imports). Packaged volumes are not known and are shown as unknown rather than guessed.
- The module is off by default (`EVE_COMPANION__INVENTORY__ENABLED=false`) and requires web sign-in.

## Alternatives
- **Store every asset row.** Allows showing item paths, costs a large rewrite per sync (tens of thousands of rows per character) and keeps more data than any feature needs. Rejected; aggregates answer every P03 and P05 question.
- **Match manual stock to synced stock by location and type.** Looks tidier, but a player who typed "100" and then syncs 100 would see 200 or 100 depending on a guess. Rejected; the player sees both and decides.
- **Reservations that span groups.** Needs an allocation policy that P05 has not defined. Rejected; a caller names the group it wants.
- **Request `esi-universe.read_structures.v1`** to name structures. A second scope with its own access rules and failures (structures that forbid the character). Rejected for P03; private aliases are enough.
- **Redis for reservations.** Faster, but reservations must survive a Redis flush and be atomic with the stock they hold. Rejected; SQLite is the source of truth.

## Trade-offs
- Item level detail is gone: the page cannot show which container holds what, only that a quantity is eligible, fitted, in a hold or unresolved.
- Consumed and released reservation rows are never pruned in P03, so the table grows with use. The active-group index keeps the hot path small. A retention rule is deferred until real volumes are known.
- An asset list changes every few minutes in game but is read hourly; availability can lag. The page shows when the assets were read.
- The category table is a judgement about EVE's flags. An unknown flag is never counted as available, which errs towards under-promising.

## Consequences
- Migrations `0018_market_data_volume.sql` and `0019_inventory.sql`; configuration keys `INVENTORY__ENABLED` and `INVENTORY__RESERVATIONS_ENABLED`.
- The production feature registry is no longer empty when inventory is on: the grants panel offers `assets`.
- The web API gains `/api/v1/stock` routes ([web API](../integrations/web-api.md)). The shared ESI client gains an authenticated call, so one rate budget covers market data and assets.
- `AccountsService` gains `with_stock` and `with_workspace_modules`.
- P05 consumes `InventoryReservations`; it must pick a group, supply an idempotency key and handle `Insufficient`, `Disabled` and `Conflict`.

## Reconsider when
A feature needs item-level paths or per-container stock; structure names are needed often enough to justify the structure scope; reservations must span groups or characters; the reservation table grows large enough to need pruning; or ESI offers a push or ETag-based asset change signal that makes hourly reads wasteful.
