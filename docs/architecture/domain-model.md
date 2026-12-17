# Domain model

Authoritative source for entities, value objects and invariants of the market and account domains.

Status: planned, filled in Phase 4.

## Accounts (Phase 3, workspaces from P01)
- A **workspace** ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)) owns a player's private data. Its id (`kernel::WorkspaceId`) is random and is not a credential: an actor reads only its own workspace, and any other workspace is answered exactly like a missing one (`NotFound`).
- A **user** is a Discord user id, attached to exactly one workspace, created with it on first use. Consent and delivery state belong to the Discord attachment. Market alerts are still keyed by Discord user id until they are rekeyed later in P01.
- A workspace has zero or more **linked characters**; exactly one is primary when any exist. A character belongs to at most one workspace. A workspace may exist without Discord (created by a browser sign-in); the Discord user then attaches to it on `/eve-login`, only if that user has no workspace yet.
- **Delivery state** is per user: `unknown` until the first test, then `ok` or `needs_attention` with the reason (app uninstalled, blocked, other). A successful test clears `needs_attention`.
- **Consent** is the time of the first confirmed `/eve-test-notification`.
