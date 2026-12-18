# Domain model

Authoritative source for entities, value objects and invariants of the market and account domains.

Status: planned, filled in Phase 4.

## Accounts (Phase 3, workspaces from P01)
- A **workspace** ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)) owns a player's private data. Its id (`kernel::WorkspaceId`) is random and is not a credential: an actor reads only its own workspace, and any other workspace is answered exactly like a missing one (`NotFound`).
- A **user** is a Discord user id, attached to exactly one workspace, created with it on first use. Consent and delivery state belong to the Discord attachment. Market alerts are still keyed by Discord user id until they are rekeyed later in P01.
- A workspace has zero or more **linked characters**; exactly one is primary when any exist. A character belongs to at most one workspace. A workspace may exist without Discord (created by a browser sign-in); the Discord user then attaches to it on `/eve-login`, only if that user has no workspace yet.
- **Delivery state** is per user: `unknown` until the first test, then `ok` or `needs_attention` with the reason (app uninstalled, blocked, other). A successful test clears `needs_attention`.
- **Consent** is the time of the first confirmed `/eve-test-notification`.

## Inventory (P03, [ADR 0030](../adr/0030-inventory-and-reservations.md))
- A **stock group** is the quantity of one type at one root location (a station, a solar system, a structure or an id the asset list did not contain) from one **source**: a character's latest complete asset snapshot, or the workspace's manual stock. Groups of different sources are never merged.
- Each unit in a snapshot falls in exactly one **category**: `eligible` (hangar, unlocked or locked), `assembled` (a singleton in a hangar), `fitted`, `hold` (cargo, bays, specialized holds), `non_transferable` (deliveries, asset safety) or `unresolved` (an unknown flag, a missing parent, a cycle or a chain deeper than 24). The categories of a group add up to the quantity read, which a property test checks. Unresolved stock is never available.
- `available = max(0, eligible − min(reserved, eligible) − floor_share)` and `deficit = max(0, reserved − eligible)`. A floor is per type for the workspace and is taken from the group with the most free units first.
- A **reservation** holds a quantity of one group for an owner reference under an idempotency key, and is `active`, `released` or `consumed`. Active reservations, and consumed reservations whose group has not been observed after the consume time (a shared millisecond still counts as not observed), reduce availability. A group missing from the latest snapshot holds no stock, so nothing consumed from it stays pending. One overview is read in one transaction. Checking and inserting happen in one transaction.
- A **snapshot** is replaced only by a complete sync. A partial or failed sync leaves the previous complete snapshot, and the grant shows the source as stale.
