# ADR 0028: Web-first personal workspaces with EVE SSO sign-in

## Status
Accepted, 2026-12-17 (owner decision). Amends [ADR 0027](0027-companion-web-and-discord.md): the browser signs in with EVE SSO, not Discord OAuth. Implementation in progress under P01.

## Context
ADR 0027 proposed Discord identity for the browser. The MVP keys every record by Discord user ID, so a browser user would first need Discord. The owner wants the web to be the main surface, with the Discord bot as an optional add-on for commands and DMs. EVE SSO proves control of a character, not of an EVE account. Characters can be transferred to another account; the SSO token's `owner` claim changes when that happens. One player has several characters. Notifications are delivered only by Discord DM.

## Decision
- A **workspace** is the owner of private data. It has its own random ID (`kernel::WorkspaceId`, 32 lowercase hex characters, 128 bits), a kind (`personal` only for now) and a creation time. Module data that belongs to a player is keyed by workspace ID, not by Discord user ID.
- **Characters** belong to at most one workspace. **Discord** is an optional attachment: one Discord user ↔ at most one workspace. Consent and delivery state stay on the Discord attachment.
- **Browser sign-in** is EVE SSO only (identity scope). A new character creates a new personal workspace; a linked character opens its workspace. Sign-in requires the stored `owner` value to match the token's. A mismatch removes the character from its old workspace and starts the new owner in an empty workspace. Links without a stored `owner` value must be confirmed once through Discord `/eve-login` before web sign-in.
- **Discord sign-in** stays as built: the interaction's user ID resolves to its workspace, created on first use. `/eve-login` with a character that already belongs to a workspace attaches the Discord user to that workspace when the Discord user has none or an empty one; otherwise it is refused for review. Workspaces are never merged silently.
- **Sessions**: random opaque cookie, only its digest stored in Redis with the actor's workspace ID; 12-hour absolute lifetime, no sliding renewal; `Secure`, `HttpOnly`, `SameSite=Lax`, host-only, path `/`. Redis loss means signing in again; protected requests are denied when the store fails.
- **No Discord OAuth**, no Discord client secret, and no new HTTP client outside `platform-eve`.
- **Frontend package manager**: pnpm, version pinned in `package.json` (`packageManager`), lockfile committed, build-only (ADR 0027).
- Existing users are migrated: one workspace per Discord user, holding their characters.

## Alternatives
- Discord OAuth for the browser (ADR 0027 proposal): needs a Discord client secret, a new HTTP adapter and an exception to the `reqwest` rule, and still forces Discord on every user.
- Workspace owned by a character: a sold character would carry its seller's data to the buyer; alts would split one player's data.
- Keep the Discord user ID as the owner key until stage two: blocks web-only users and forces a second rekey later.

## Trade-offs
Browser sign-in depends on EVE SSO availability. Web-only users receive no notifications until they connect Discord. Existing links need one Discord `/eve-login` before web sign-in. Modules keyed by Discord user ID (market alerts) must be rekeyed by migration.

## Consequences
New migration rebuilding the accounts tables around `accounts_workspaces`. Kernel gains `WorkspaceId`; new ports take the actor's workspace ID, and authorization compares it with the resource's workspace in the service. Account deletion removes the workspace and revokes its sessions. Corporation stage two adds organization workspaces beside personal ones without moving personal data.

## Reconsider when
CCP offers an account-level identity, notifications gain a non-Discord channel, or a use case needs Discord identity in the browser.

## Update 2026-12-17 (P01 slice 6)
The dashboard only reads data, and the web cannot create alerts yet, so market alerts and `UserDataEraser` stay keyed by Discord user ID for now. The dashboard reaches them through the existing alert-count port of the accounts module using the Discord user attached to the signed-in workspace. The rekeying migration in the consequences above moves to the first phase in which the web creates or edits alerts.

## Update 2026-12-18 (P02)
Identity-only sign-in still keeps no refresh token. Extra EVE permissions are a separate, explicit consent per workspace character, held by the grants module ([ADR 0029](0029-credential-retention-and-grants-module.md)). The consent returns through the same OAuth callback as sign-in, told apart by the `g1.` state prefix, and only the browser session of the workspace that started it can finish it. The `owner` claim stored per character at sign-in is what lets a refresh detect a transferred character.

## Update 2026-12-18 (P01 hardening)
The alert-count port is now keyed by workspace (`kernel::ActiveAlertCount::active_alerts(&WorkspaceId)`), so the accounts module no longer names a Discord user to ask for it. The composition root implements it by mapping the workspace to its attached Discord user and counting that user's alerts; a workspace without Discord has none. Market alerts and `UserDataEraser` stay keyed by Discord user ID and no migration was added. The owner chose this narrower step over adding a `workspace_id` column to alerts now. The rekeying migration still moves to the first phase in which the web creates or edits alerts.

Anonymous sign-in starts gain a per-client-address limit beside the global one. The address is the connection's peer address; `X-Forwarded-For` is believed only from proxies the owner lists, and the list is empty by default. The address selects a counter and nothing else.
