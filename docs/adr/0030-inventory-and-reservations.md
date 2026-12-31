# ADR 0030: Inventory, availability and reservations

## Status
Accepted, 2026-12-18, for P03. Builds on [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (workspace ownership), [ADR 0029](0029-credential-retention-and-grants-module.md) (grants and sync sources) and [ADR 0025](0025-account-deletion-across-modules.md) (deletion across modules). No new infrastructure: SQLite holds everything, Redis holds nothing for inventory.

## Context
Later modules (P05 production planning) must know how much of an item a player can actually use, and must be able to hold stock for a job without two jobs promising the same last stack. ESI returns assets as a flat list in which every row points at a parent: a station, a solar system, or another row (a hangar container, a ship, a fitted module). Some of that stock cannot be used (fitted modules, cargo in a ship, items in asset safety), some rows point at parents the list does not contain (a structure the character may not read), and a list can be inconsistent when it changes between pages. The player also keeps stock ESI cannot see, and wants to keep some stock back.

## Decision
- A new module `modules/inventory` depends on `kernel` and platform crates only. `kernel` carries the ports: `InventoryReservations` (the only surface other modules use), `StockConsole` (web API) and `TypeVolumes` (implemented by the market catalog, so inventory never reads another module's tables).
- **Assets are synced through the P02 grant platform** as the source `assets`, feature `assets`, scope `esi-assets.read_assets.v1`, hourly. A sync reads every page or fails: a page set with a `Last-Modified` that changes, a missing page or more than 500 pages is an error and commits nothing. The previous complete snapshot stays and the grant reports `stale`.
- **Only aggregates are stored.** The resolver walks parent links in memory (depth limit 24, cycle safe) and the store keeps one row per snapshot, root location, root kind and type, with five counts: `eligible`, `assembled`, `fitted`, `hold`, `non_transferable` and `unresolved`. Individual items are not stored. A snapshot is replaced in one transaction; the current and the previous snapshot are kept so the page can show the change.
- **Categories come from `location_flag` and the ancestors.** Eligible: `Hangar`, `Unlocked`, `Locked`. An assembled singleton in a hangar is `assembled`. Slot flags are `fitted`. Cargo, bays and `Specialized*` holds are `hold`. `AutoFit` (ships and deployables in space), `Deliveries`, `AssetSafety` and similar are `non_transferable`. An unknown flag, a cycle, a depth over the limit or a missing parent is `unresolved` and is never counted as available, except for the structure case in the [amendment](#amendment-structures-reported-as-items): a missing parent whose child sits in a `Hangar` is a structure root. A restriction of an ancestor (a ship's hold or a ship in space) carries down to its contents; `assembled` does not.
- **Locations.** The root of a chain is a station, a solar system, "other" (a structure) or missing. No structure scope is requested ([ADR 0012](0012-oauth-credential-retention.md) minimal scopes): structures keep their id and take a private alias the player types. A structure is the `location_id` of a root row of type `other`, or, for corporation structures, the id of an item that is not in the character's list (see the amendment). NPC station names come from the SDE.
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

## PostgreSQL amendment ([ADR 0033](0033-postgresql-and-checked-sql.md))
Storage is PostgreSQL after the cutover; the decisions above stand. The atomicity that SQLite's single writer gave now comes from explicit locks. Every inventory write that reads stock first (`reserve`, `commit_snapshot`, character purge, workspace erase) locks the workspace row with `SELECT ... FOR NO KEY UPDATE` before it reads. The workspace is the stable owner: it exists before any reservation does, so even the first reservation of a group is serialized, and a workspace delete waits for the lock holder. `FOR NO KEY UPDATE` does not block child inserts, whose foreign keys only need a key share. Of two requests for the last units the second waits, then reads the stock with the first one's reservation in it. Duplicate requests share an idempotency key and return one reservation (the unique index is the final guard). `release` and `consume` are one conditional update, so exactly one final state wins. Views built from several reads (`available`, the stock overview) run in one `REPEATABLE READ` read-only transaction. A deadlock or lock timeout reruns the whole transaction (`retry_transaction`); nothing outside the database happens inside it. `concurrency_tests` (`modules/inventory/src/concurrency_tests.rs`) race separate pools for last units, duplicate keys, release against consume, sync against reserve, and erase against reserve.

## Amendment: structures reported as items
Status: accepted 2026-12-20, after the first production asset sync.

**Evidence.** The first sync left 56 stock groups (107,224 units) unresolved under two ids, both corporation Upwell structures the owner aliases. The resolver assumed a structure root arrives as `location_type: "other"`. For corporation structures ESI reports `location_type: "item"` with the structure's item id, and the structure is not a row of the character's own asset list (the evetools issue 1334 and its fix describe `item` rows that point at a corporation structure). The ESI documentation says only that structure ids are "usually" 64-bit and that item, structure and customs-office ids share a range. The raw flags of the production rows were not stored, only aggregates, so the flag `Hangar` below is an assumption from the documented flag list and the behaviour of personal structure items, not a confirmed observation.

**Rule.** When the chain walk stops because a parent item is missing from the snapshot, and the last item of the chain (the one whose `location_id` is the missing id) has `location_flag` `Hangar`, the missing id is a place the character cannot name: root location is that id, root kind `other`. The category comes from the flags as before: a `Hangar` item is `eligible`, a singleton is `assembled`, contents of a container or hull there inherit its restriction. Every other case stays `unresolved`: a missing parent with any other flag (`Cargo`, `DroneBay`, slots, `Unlocked` or `Locked` of a container whose own parent is missing, `Deliveries`, `AssetSafety`, unknown flags), cycles and chains deeper than 24. Rows under a structure id that stay unresolved are grouped with the structure (same id, same root kind) so one place is one stock line, and they remain unavailable. No new scope, no migration: the next asset sync recomputes the groups. Each sync logs how many assets resolved by this rule and how many stayed `MissingParent`.

**Alternatives rejected.**
- *Id range heuristic* (treat ids above 1,000,000,000,000 as structures): ESI says the ranges of items, structures and customs offices overlap, so a container could be taken for a place and its contents counted as available.
- *Structure scope* (`esi-universe.read_structures.v1`): resolves names, not the root problem (the id is already known), and widens the grant. It stays rejected.
- *Leaving the rows unresolved*: safe but makes corporation structure stock unusable for reservations.

**Trade-off.** A structure whose items ESI reports as item-in-`Hangar` is trusted. If a character holds a hangar item whose parent is missing for another reason (a partial or inconsistent snapshot), it is treated as stock at that id. A single sync reads every page or fails ([above](#decision)), which limits this, and the id only becomes visible as a stock line the owner can alias or ignore.

**If the flag assumption is wrong,** nothing is lost: the rows keep the old `unresolved` result. The per-sync log (`structure_roots`, `missing_parent`, `unknown_flag`, and the distinct `missing_parent_flags` and `unknown_flags` counts) shows which happened.

**Reconsider when** production flags show another flag for these rows, ESI documents a structure location type for assets, or a case appears where a `Hangar` item under a missing parent was not a structure.

## Reconsider when
A feature needs item-level paths or per-container stock; structure names are needed often enough to justify the structure scope; reservations must span groups or characters; the reservation table grows large enough to need pruning; or ESI offers a push or ETag-based asset change signal that makes hourly reads wasteful.

## Amendment: assembled modules and blueprints
Status: accepted 2026-12-22, after the owner saw blueprints, modules and ships all in "Not counted".

**Evidence.** Stock groups in the running development database showed every blueprint (for example `Heron Blueprint`, `1MN Afterburner I Blueprint`) and every loose, unfitted module (`Miner I`) as `assembled`, with no `eligible` units. The resolver turned any singleton in a hangar into `assembled` and never looked at the type. ESI reports blueprints as singletons, and a module that was fitted and removed, or unpacked, is a singleton too. So the one rule that is right for ships and containers also hid stock that can be used as it is.

**Decision.** A singleton in a hangar is `assembled` only when its type's SDE category is not one of module (7), charge (8), blueprint (9), drone (18), subsystem (32) or fighter (87). Those singletons are `eligible`. Ships (6), deployables (22), starbases (23), structures (65), containers and every type whose category is unknown stay `assembled`. The flag still decides first: a singleton module in a slot is `fitted`, in a hold `hold`, in `Deliveries` or `AssetSafety` `non_transferable`, and a restriction of an ancestor still carries down. Blueprint originals and copies are not told apart; the rule treats both as available.

**How the category arrives.** The SDE `groups` table maps `groupID` to `categoryID`. The catalog import joins it to `types` and stores `market_data_types.category_id` (migration 0002, which also clears the stored SDE release so the next start re-imports). `kernel::TypeCategories` is the port; `inventory` reads it once per asset sync for the distinct types and passes the map to the resolver. `inventory` does not depend on `market-data`. A type with no stored category is absent from the answer and stays `assembled`: unknown is never guessed usable. If the lookup itself fails, the sync ends as a transient error and publishes nothing, so a catalog outage cannot silently turn usable stock back into "not counted".

**Alternatives rejected.**
- *Counting every singleton in a hangar*: ships and containers are not stock a trip can load as it is; a ship has to be repackaged and a container emptied.
- *Hard-coded type ids or group ids*: breaks with every SDE release; the category comes with the data.
- *`is_blueprint_copy` from ESI*: the field is not needed for the rule and is not read. Telling originals from copies would matter for a later contract or trade feature.
- *Storing a flag per asset*: item rows are never stored ([above](#decision)).

**Trade-offs.** A singleton module or blueprint that is in fact not for sale, such as a loaded charge, counts as available. A blueprint that an industry job is using is not checked separately. A new SDE category that deserves the same treatment needs a code change to the allowlist, by design: the safe default is "not counted".

**Consequences.** The next static-data import fills `category_id`, and the next asset sync of each character recomputes the stock; until then the stock overview keeps the earlier numbers. The web "Not counted" help text says ships and containers instead of any assembled item.

**Reconsider when** a category outside the allowlist turns up as usable stock (for example assembled deployables someone wants to haul), a feature needs originals and copies apart, or the SDE changes its `groups` or `categories` tables.

## Amendment: free stock by type
Status: accepted 2026-12-31, for L03 task T4 ([ADR 0046](0046-build-tree-on-the-planning-module.md), [L03 design](../superpowers/specs/2026-12-31-l03-build-planner-design.md) §4.3 and §6).

**Change.** The inventory service gains one read, `FreeByType(ctx, actor, types)`. For each asked item type it returns the groups that have free units across every source and location of the actor's workspace, as `FreeGroup{Key, Free}` in group order. `Free` is the `Available` number of [Availability](#decision): eligible units less active reservations, consumed units not yet seen gone, and the floor. A group with no free unit is not listed, so reserved units never appear free. All types are read in one read transaction, so the answer never mixes two states. A storage failure is `ErrUnavailable` and returns no partial answer; a workspace that is gone has no stock. The method reserves nothing and changes no decision above: reservations still name exactly one group, and only inventory decides what is available.

**Why.** The build planner picks stock for a part from groups it does not know in advance. `Available` answers for one exact group, so a listing per type was missing (design gap G4). Planning defines the port it needs (`StockGroups`) and `internal/app` adapts this method to it; inventory imports nothing from planning.

**Not changed.** No migration, no new table, no new scope. The floor is still taken from the groups with the most free units first, so it is already out of the listed numbers.

**Reconsider when** a caller needs the reserved and floor numbers per group as well, or asks for more types in one call than one read transaction should hold (planning bounds a tree to 150 nodes).
