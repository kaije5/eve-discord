# Domain model

Authoritative source for entities, value objects and invariants of the market and account domains.

Status: planned, filled in Phase 4.

## Accounts (Phase 3, workspaces from P01)
- A **workspace** ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)) owns a player's private data. Its id (`kernel::WorkspaceId`) is random and is not a credential: an actor reads only its own workspace, and any other workspace is answered exactly like a missing one (`NotFound`).
- A **user** is a Discord user id, attached to exactly one workspace, created with it on first use. Consent and delivery state belong to the Discord attachment. Market alerts are still keyed by Discord user id until they are rekeyed later in P01.
- A workspace has zero or more **linked characters**; exactly one is primary when any exist. A character belongs to at most one workspace. A workspace may exist without Discord (created by a browser sign-in); the Discord user then attaches to it on `/eve-login`, only if that user has no workspace yet.
- **Delivery state** is per user: `unknown` until the first test, then `ok` or `needs_attention` with the reason (app uninstalled, blocked, other). A successful test clears `needs_attention`.
- **Consent** is the time of the first confirmed `/eve-test-notification`.

## Obligations (P04, [ADR 0031](../adr/0031-contracts-and-obligations.md))
- An **obligation** is a contract the workspace owes or is owed: imported from a character's ESI contracts (issuer, assignee or acceptor, never a contract the character only sees) or added by hand. Its terms are stored from the character's side: `isk_in`, `isk_out`, `collateral` and, for a courier, the volume.
- Its **phase** is computed by the clock from the stored status and the deadline: `open`, `expired` (outstanding past its expiry), `in_progress`, `overdue` (an accepted courier strictly past acceptance plus its days), `settled` or `closed`.
- **Items** are `known`, `hidden` (ESI would not say), `sealed` (a courier: never listed, never stock, never valued), `pending` or `none`. Items received are valued at buy orders and items given at sell orders by walking a price ladder; a line is `priced`, `partial`, `stale`, `no_orders`, `not_collected`, `unknown_location` or `unpriced`, and the net estimate exists only when every line is fully priced from fresh data.
- **Evidence** of acceptance and completion is stored once and never rewritten; a contradicting later sighting only raises a flag.
- **Reconciliation** of a settled imported exchange: `no_asset_data`, `awaiting_assets` (the character's latest asset observation is older than the completion), `needs_review`, then `acknowledged` for the version the player saw. Nothing moves stock or ISK.

## Trips and custody (P05, [ADR 0032](../adr/0032-trips-and-custody.md))
- A **trip** belongs to a workspace and has a name, an origin and destination label, route notes per leg (gate jumps and wormhole crossings, each possibly unknown) and a version. Its **phase** is derived from its lines: draft, allocated, partly collected, in transit, partly delivered, complete or cancelled. It is never stored.
- A **hold** is declared by the pilot: a usable capacity in cubic metres and either *general* (any item with a known volume) or *specialised* with a list of accepted item types. Capacity is checked per hold and per leg.
- A **line** is one item type in one hold on one leg. An *outbound* line names a stock group and holds a reservation, and is collected all at once. A *return* line is a shopping entry with a `requirement_ref`, and is collected and delivered in parts. Each line keeps four totals: collected, delivered, returned and lost.
- **Custody** is what was collected and not yet delivered, returned or lost. A trip is complete only when custody is zero. Cancelling releases uncollected reservations and keeps custody open. The 200-trip workspace limit is checked under a lock on the workspace row, so two simultaneous creates cannot both pass it, and counts drafts and other open trips, including cancelled trips with unresolved custody. Completed trips and cancelled trips with no outstanding custody remain in history.
- A **confirmation** says "total is now T, I saw P". Equal to T is a no-op success; not P is a conflict. Each applied step writes one **custody event** with the channel (web or Discord).
- An **exit report** is a dated manual statement of where the pilot left known space. It is *fresh* or *stale* by age and matters only when a leg records wormhole crossings.

## Inventory (P03, [ADR 0030](../adr/0030-inventory-and-reservations.md))
- A **stock group** is the quantity of one type at one root location (a station, a solar system, a structure or an id the asset list did not contain) from one **source**: a character's latest complete asset snapshot, or the workspace's manual stock. Groups of different sources are never merged.
- Each unit in a snapshot falls in exactly one **category**: `eligible` (hangar, unlocked or locked), `assembled` (a singleton in a hangar), `fitted`, `hold` (cargo, bays, specialized holds), `non_transferable` (deliveries, asset safety) or `unresolved` (an unknown flag, a missing parent, a cycle or a chain deeper than 24). A missing parent is a structure root, not unresolved, when the item under it is in a `Hangar`: ESI reports corporation structures as items missing from the character's list ([ADR 0030](../adr/0030-inventory-and-reservations.md#amendment-structures-reported-as-items)). Any other flag under a missing parent stays unresolved. The categories of a group add up to the quantity read, which a property test checks. Unresolved stock is never available.
- `available = max(0, eligible − min(reserved, eligible) − floor_share)` and `deficit = max(0, reserved − eligible)`. A floor is per type for the workspace and is taken from the group with the most free units first.
- A **reservation** holds a quantity of one group for an owner reference under an idempotency key, and is `active`, `released` or `consumed`. Active reservations, and consumed reservations whose group has not been observed after the consume time (a shared millisecond still counts as not observed), reduce availability. A group missing from the latest snapshot holds no stock, so nothing consumed from it stays pending. One overview is read in one transaction. Checking and inserting happen in one transaction.
- A **snapshot** is replaced only by a complete sync. A partial or failed sync leaves the previous complete snapshot, and the grant shows the source as stale.
