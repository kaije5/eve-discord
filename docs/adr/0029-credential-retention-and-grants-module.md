# ADR 0029: Credential retention and the grants module

## Status
Accepted, 2026-12-18 (owner decision). Revisits [ADR 0012](0012-oauth-credential-retention.md), whose reconsideration condition ("a feature needs authenticated ESI access") is met by P03 onward. Implementation in progress under P02; see the [design](../superpowers/specs/2026-12-18-p02-grants-design.md) and [plan](../superpowers/plans/2026-12-18-p02-grants.md).

## Context
Login keeps no token (ADR 0012). Personal modules from P03 on read the player's own data from ESI and need a refresh token per character. The MVP stores nothing that could be misused if the database leaked, and that property must survive for users who grant nothing. Accounts already owns identity, Discord delivery and sessions ([ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md)); it is the largest module of the workspace.

## Decision
- A new module `modules/grants` is the only place that holds credentials. Other modules get a short-lived access token through the kernel port `AccessTokens` and never see a refresh token.
- A grant belongs to one workspace and one verified character. Consent is incremental and per feature: a signed-in browser asks for exactly the scopes of the registered features it enables. The callback must return the same character with the same `owner` hash and every requested scope, and the browser session must belong to the workspace that started the consent.
- Refresh tokens are encrypted with AES-256-GCM through `aws-lc-rs` (already in the tree), with the grant, workspace and character as associated data. The key is `SECURITY__ENCRYPTION_KEY`; an optional decrypt-only `SECURITY__ENCRYPTION_KEY_PREVIOUS` supports rotation, and a background job re-encrypts rows. A missing or wrong key fails closed. Access tokens live only in process memory.
- Refresh runs under a per-character lease. Every grant carries a generation that changes on connect, disconnect and reauthorization; sync jobs carry the generation they were scheduled for and do nothing when it changed.
- The OAuth callback stays one route and one registered redirect URI. Grant states carry the prefix `g1.`; accounts hands such states to grants through the kernel port `GrantCallback`.
- Modules register `SyncSource`s. The production registry is empty in P02, so no feature can request a scope and no placeholder source exists. P03 registers the first.
- Disconnect, character removal, owner transfer and workspace deletion delete credentials in one transaction, revoke at EVE on a best-effort basis, and purge each source's data.
- The module is off by default (`EVE_COMPANION__GRANTS__ENABLED=false`) and requires web sign-in.

## Alternatives
- Extend `modules/accounts`: fewer ports, but accounts would also own tokens and sync scheduling.
- Vault and runner in a platform crate: disabling a module and reauthorization are domain rules; platform crates hold adapters.
- A second OAuth callback for grants: leaves the login callback untouched, but needs a second registration in the EVE developer portal whose limits are unverified.
- Ask for every scope at login: larger blast radius and a consent screen that makes players refuse.

## Trade-offs
Two more kernel ports and a small change to the accounts callback, the most security-sensitive route. A source that is mid-commit at the instant of a disconnect can write once more; the runner re-purges after every job to remove it.

## Consequences
Migration `0012_grants.sql`; new settings; accounts calls grants for the grant list and for deletion; new modules that store per-workspace data implement `WorkspaceDataEraser` ([ADR 0025](0025-account-deletion-across-modules.md)). The identity-only path, `exchange_code`, still never reads a refresh token.

## Reconsider when
A scope's token must be shared across workspaces, a hardware key store or external KMS is available, or ESI offers per-feature tokens without a refresh token.
