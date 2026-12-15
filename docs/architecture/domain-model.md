# Domain model

Authoritative source for entities, value objects and invariants of the market and account domains.

Status: planned, filled in Phase 4.

## Accounts (Phase 3)
- A **user** is a Discord user id. Alerts and consent belong to the user, not to a character.
- A user has zero or more **linked characters**; exactly one is primary when any exist. A character is linked to at most one user.
- **Delivery state** is per user: `unknown` until the first test, then `ok` or `needs_attention` with the reason (app uninstalled, blocked, other). A successful test clears `needs_attention`.
- **Consent** is the time of the first confirmed `/eve-test-notification`.
