# ADR 0025 — Delete an account through per-module erasers

## Status
Accepted and implemented in Phase 8. Extends ADR 0003 and ADR 0022.

## Context
The master prompt (§16) asks to "define user data deletion and account unlinking behavior"; §7 keeps alert data unless the user explicitly requests deletion. Phase 7 left only a manual operator procedure ([data retention](../security/data-retention.md)). A user's data lives in two modules: `accounts` (user row, consent, delivery state, linked characters) and `market-alerts` (alerts, crossings, notification records, and the alerts' market-demand holders in `market-data`). Modules may not import each other (ADR 0003). Cross-module calls go through `kernel` ports wired in the composition root (ADR 0022).

## Decision
- `kernel` defines `UserDataEraser { module(), erase_user(user) -> rows }`. Every module that stores per-user data implements it. `market-alerts` provides `AlertEraser`.
- `/eve-delete-account` asks for confirmation with owner-checked buttons. On confirmation the accounts service runs every eraser, deletes its own rows (characters, then the user row) in one transaction, then runs every eraser again to catch rows created during the deletion.
- `AlertEraser` first marks the user's alerts `deleted` and raises their version in one transaction, so an evaluation already in flight fails its guarded write. It then releases the alerts' demand holders. A second transaction deletes the notification records, crossings and alerts.
- Each step is idempotent. If a step fails, the command reports an error, the account row stays, and the user can run the command again.

## Alternatives
- One SQL transaction across all module tables, run from the composition root. This gives full atomicity but puts knowledge of module tables outside their owners, which ADR 0003 forbids.
- A deletion job sent through the outbox. A retried job would replace the user's manual retry, but it adds a job type, a queue and a status the user cannot see. It is no more atomic, because each module still commits on its own.
- Soft deletion with later purging by retention. Data would stay for up to the retention period after the user asked for removal.

## Trade-offs
- Deletion is not atomic across modules. A crash can leave alerts erased while the account remains. The account row is deleted last, so a retry finds the account and finishes the deletion.
- A Discord message already handed to Discord cannot be recalled. A message in flight during the deletion is still delivered and its job ends without saving a result. A delivery job for an erased crossing finds no row and ends.
- Backups keep the data until they expire. No tool rewrites old backups.

## Consequences
- New modules that store per-user data must implement `UserDataEraser` and be registered in `apps/companion/src/wiring.rs`. The architecture review checks this.
- `/eve-logout` stays limited to unlinking characters.
- Shared market data is keyed by market, not by user, and stays. A market whose last holder was released is no longer collected.

## Reconsider when
- A module needs deletion steps that cannot be repeated safely.
- A legal requirement asks for removal from backups within a fixed time.

## Update 2026-12-18 (P02)
Deletion now has a second hook: `kernel::WorkspaceDataEraser`, implemented by the grants module and called by `AccountsService::delete_account` before and after the user rows are removed, like the alert step. It deletes every grant of the workspace (credential, features, sync state, schedules), asks EVE to revoke the token and purges each source's data. Characters leaving a workspace (logout or a sale) reach the grants module through `CharacterRemovalListener` after they are unlinked; the removal is recorded in the same transaction as the unlink and retried until every listener has run (migration 0013). See [ADR 0029](0029-credential-retention-and-grants-module.md).
