# P02 · Grants and synchronization · design

Status: module placement approved by the owner, 2026-12-18; the owner then chose the shared OAuth callback over a separate one, and this document follows that choice. Date: 2026-12-18. Refines the P02 section of the [personal modules specification](2026-12-17-personal-modules.md) and the [delivery plan](../plans/2026-12-17-personal-first.md). Decisions the owner made in conversation are marked **owner**; the rest are the author's calls and can be changed.

## Intent

Players sign in with identity only today, and Companion keeps no EVE credential. P03 and later phases need authenticated ESI reads. P02 builds the one place that holds those credentials and the machinery that uses them, so every later feature can ask for data without handling tokens itself. A player can see exactly which permissions each character has granted, withdraw them at any time, and keep using identity-only login and public market alerts without granting anything.

## Goals

- Scoped, per-character consent started from a signed-in web session. A grant belongs to one workspace and one verified character.
- Encrypted retention of refresh tokens, renewal under a per-character lease, key rotation, revocation and purge.
- A generic synchronization runner that modules plug into: scheduling, fencing by grant generation, ESI error budget and cache headers, staged-then-atomic results, last complete generation preserved on failure, visible per-source sync status.
- Disconnect, character removal, owner transfer and account deletion all stop work and discard credentials.
- A list of grants and their effective scopes through the web API and the dashboard.

## Non-goals

- **owner:** No real ESI data is fetched in P02. No asset tables, no asset parsing. P03 registers the first real sync source.
- No new feature UI beyond the grant list and disconnect. No "connect" control is shown until a module registers a feature that needs scopes, which first happens in P03.
- No Discord-initiated consent. Discord shows the web address, as `/eve-dashboard` already does.
- No corporation, wallet, mapper or guild scopes.

## Anti-goals

- A refresh or access token visible to any module other than `grants`, or present in logs, `Debug` output, metric labels, errors, fixtures, or backups in plaintext.
- Silently switching pilots, reusing a token for another character, or widening a grant without a visible consent step.
- A placeholder sync source or fake integration reachable from production wiring.
- Identity-only users losing anything they have today.

## Constraints

- Modules depend on `kernel` and platform crates only ([ADR 0003](../../adr/0003-workspace-boundaries.md)). Everything below crosses module boundaries through kernel ports wired in `apps/companion/src/wiring.rs`.
- SQLite is the source of truth. Redis holds leases, OAuth state and rate-limit state, and must be rebuildable. No network I/O inside a database transaction.
- ESI rules: `User-Agent`, `X-Compatibility-Date`, error budget, honor `Expires`, `ETag` and `Retry-After`.
- Secrets use `secrecy`. Tests use no real credentials; everything runs against Wiremock.
- A new ADR (0029) revisits the "do not retain" decision of [ADR 0012](../../adr/0012-oauth-credential-retention.md) before any token is stored. ADR 0012 gets an update note, not an edit of its decision.

## Approaches considered

1. **Extend `modules/accounts`.** Fewest ports; matches the plan's wording. Rejected: accounts is already 1,858 lines of service plus 1,218 of SQLite, and would also own tokens and sync scheduling.
2. **New `modules/grants`. Chosen (owner).** One small module owns every credential. Costs a handful of kernel ports. Departs from the plan's "use accounts"; recorded in ADR 0029.
3. **Vault and runner in a platform crate.** Rejected: disabling a module and requiring narrower reauthorization are domain rules, and platform crates hold adapters.

## Design

### Module and ports

`modules/grants` depends on `kernel`, `platform-eve`, `platform-storage` and `platform-jobs`. New kernel ports:

| Port | Implemented by | Used by | Purpose |
|---|---|---|---|
| `WorkspaceCharacters` | accounts | grants | Does this character belong to this workspace, with this `owner_hash`? |
| `GrantCallback` | grants | accounts callback | `complete(state, code, session_workspace)` for a state that belongs to a grant consent. Accounts resolves the browser session itself and passes the workspace; grants never reads cookies. |
| `GrantConsole` | grants | accounts web API | `list`, `start_consent`, `disconnect`, `effective_scopes`. |
| `AccessTokens` | grants | feature modules | A short-lived access token for workspace, character and feature. The refresh token is never returned. |
| `SyncSource` | feature modules | grants runner | Declares feature, scopes and interval; `run` returns a staged result; `commit` and `purge` are idempotent. |
| `WorkspaceDataEraser`, `CharacterRemovalListener` | grants (later also other modules) | accounts | Erase a workspace's data; react when a character is unlinked, transferred or changes owner. |

`UserDataEraser` stays keyed by Discord user for market alerts (see the [ADR 0028](../../adr/0028-web-first-workspaces-and-eve-sign-in.md) update). Grants belong to workspaces and web-only users have no Discord ID, so grants uses the workspace-keyed eraser. Accounts runs both families on deletion.

### Data model (migration `0012_grants.sql`, tables prefixed `grants_`)

- `grants_grants`: `grant_id` (random), `workspace_id`, `character_id` (unique per workspace), `owner_hash`, `scopes` (sorted, space-joined), `generation` (integer, bumped on every disconnect, narrowing or reauthorization), `status` (`active`, `needs_reauth`), `refresh_ciphertext`, `key_id`, `created_at`, `updated_at`.
- `grants_features`: `grant_id`, `feature`, `enabled_at`. The effective scope set is the union of the scopes of enabled features. A grant never holds a scope that no enabled feature needs; narrowing requires a fresh consent.
- `grants_sync_state`: `grant_id`, `source`, `last_complete_at`, `last_attempt_at`, `next_eligible_at`, `error_state` (`ok`, `stale`, `rate_limited`, `reauth_required`, `upstream_error`), `failures`, `etag`.
- No foreign key to accounts tables: modules do not reference each other's tables (market alerts do the same). `WorkspaceDataEraser` and `CharacterRemovalListener` delete the rows; each delete removes the grant, features, sync state and ciphertext in one transaction.

### Consent flow

1. The signed-in browser calls `POST /api/v1/grants` with a character and a feature list. Accounts' web layer calls `GrantConsole::start_consent`. Grants checks `WorkspaceCharacters`, computes the required scope set from registered features only, and stores `{workspace, character, owner_hash, features, verifier}` as one-time state (Redis, short TTL, bound to the session). It returns the SSO URL with PKCE and exactly those scopes.
2. EVE redirects to the **existing** callback, `GET /auth/callback`, with the same registered redirect URI as login (**owner**). No new URI is registered at EVE. Grant states carry a fixed prefix (`g1.`) that login states never have. The accounts callback checks the prefix before touching the state: a prefixed state is handed, unconsumed, to `GrantCallback::complete` together with the workspace of the browser session (resolved by accounts from the session cookie; none if signed out); anything else follows the unchanged login path. Accounts renders the result page and redirect from the returned outcome, so grants has no HTTP route and no cookie access. Grants takes the state once and requires the session workspace to equal the one stored in it. It exchanges the code with a new `platform-eve` method that returns the refresh token, validates the JWT, and requires: subject equals the character in the state, `owner` equals the stored hash, and the granted scopes include every requested scope.
3. Any mismatch discards the tokens, stores nothing and shows a generic page. Success encrypts the refresh token, writes grant and features in one transaction, bumps the generation and schedules the first sync of each registered source.
4. Identity-only sign-in is untouched: `exchange_code` still never deserializes a refresh token.

### Encryption and rotation

- AES-256-GCM through `aws-lc-rs`, already in the tree for rustls, so no second TLS or crypto stack (verify with `cargo tree -d`). Random 96-bit nonce per encryption. Associated data: `grant_id`, `workspace_id`, `character_id`, so a ciphertext cannot be moved to another row.
- Key ring: the existing `SECURITY__ENCRYPTION_KEY` is current; a new optional `SECURITY__ENCRYPTION_KEY_PREVIOUS` is decrypt-only. The key ID is the first four bytes of SHA-256 of the key, stored with each ciphertext. A rotation job re-encrypts rows still on an old key ID in small batches. Startup fails when grants are enabled and a stored `key_id` matches no configured key.
- **Key unavailable or wrong:** grants fail closed. Sync jobs stop and sync state shows `reauth_required`; nothing falls back to plaintext. Identity login and market alerts keep working.

### Refresh and access tokens

- Refresh runs under a Redis lease per character, with the lease re-checked before persisting. Access tokens live only in process memory with their expiry; they are never written to SQLite or Redis. A rotated refresh token replaces the old ciphertext in one write guarded by generation.
- A refresh response is validated like a login: signature, issuer, audience, expiry, subject equals the character, `owner` equals the stored hash. A changed owner means the character moved accounts: the grant is deleted. A rejected refresh token (`invalid_grant`) marks the grant `needs_reauth` and stops its jobs. Transient failures use the existing retry policy.

### Synchronization runner

- One job type, `grants.sync`, typed input `{grant_id, source, expected_generation}`, queue `AuthRefresh` (already defined, unused), idempotency key `grant_id:source:expected_generation:slot`. Scheduling uses the existing SQLite scheduler; recurrence respects each source's interval and ESI `Expires`.
- Handler order: load the grant; stop if the generation differs, the status is not `active`, or the feature is disabled; take the per-character lease; obtain an access token; call `SyncSource::run`; recheck the generation; `commit`; write sync state. If the generation went stale during the run, call `purge` again and skip the commit.
- A paged result is staged by the source and committed atomically by it. A failed or partial run leaves the last complete generation in place and sets `stale` with a reason. Unknown, stale, unavailable and zero stay distinct states in what users see.
- ESI calls use the existing error budget in `platform-eve`. A 420 or 429 sets `rate_limited` with the server's retry time and defers the schedule instead of sleeping.
- The registry in production wiring is empty in P02. Tests register a mock asset source.

### Disconnect, removal and deletion

- Disconnect: in one transaction bump the generation and delete features, ciphertext and sync rows. After the commit, attempt a revoke at EVE (best effort; failure is logged and counted), then call each source's `purge` for that character. Queued jobs notice the generation change and end.
- Character unlink, owner transfer and workspace deletion take the same path through `CharacterRemovalListener` and `WorkspaceDataEraser`. A late sync result after deletion is a no-op: the generation check fails, and the post-run recheck purges again.
- Residual window, documented rather than hidden: a source that began its own commit just before the disconnect committed can write once more; the post-run recheck purges it within the same job.

### Web API and dashboard

`GET /api/v1/grants` (characters, features, effective scopes, per-source sync state), `POST /api/v1/grants` (start consent), `DELETE /api/v1/grants/{grant_id}`. All require the session. The workspace comes from the session, never from the request, and another workspace's grant answers 404. The dashboard panel lists grants and offers Disconnect; "Connect" appears only for registered features, so it is absent in P02 production. Responses never contain tokens or ciphertext.

### Observability

Metrics carry no character or workspace labels: grant counts by status, refresh results, sync results by source and outcome, rate-limit deferrals, key-ID distribution, purge counts. Logs carry the grant ID and correlation ID, never tokens, ciphertext or scope lists tied to a character.

## Test plan (outline; failing test first for each)

Wrong character in callback; wrong `owner`; missing scope; another browser or workspace completing a consent; replayed state; concurrent refresh for one character making one upstream call; `invalid_grant` marks `needs_reauth`; refresh rate limit and 420 deferral; replay after disconnect; deletion during sync; late commit after disconnect; key missing, wrong key, rotation and re-encryption; ciphertext moved between rows fails; identity-only user still receives public alerts; Redis reset loses only leases, access tokens and state, not grants; disconnect revokes upstream when available and still deletes when not; no token in `Debug`, logs or API bodies; isolation: user B cannot read, start or disconnect user A's grant.

## Rollout and recovery

A new setting `EVE_COMPANION__GRANTS__ENABLED` (default `false`, author's call) turns the module on: when off there are no grant routes, no jobs, and the callback never routes a state to grants. Enabling requires web sign-in to be enabled and the encryption key present; startup fails otherwise. No change at EVE is needed. Rollback: disable, then run the purge job to delete ciphertext; migration `0012` stays applied and harmless. Back up the database before enabling, as with migration `0011`.

## Documentation to update with the change

ADR 0029 and an ADR 0012 update note; `docs/integrations/web-api.md`; `docs/operations/configuration.md` (new settings, key rotation procedure); `docs/security/secrets-management.md` and data retention; `docs/architecture/` dependency graph; `docs/project-status.md`; ADR 0025 consequences for the workspace-keyed eraser; the link in `docs/README.md`.

## Left to the builder

The exact `SyncSource` signatures and result types; the rotation job's batch size; metric names; the panel's copy; the mechanism of the second purge pass, provided the tests above pass.

## Open items for the owner

1. Confirm that the EVE developer application lists the scopes later features will need (it only grants registered scopes). Live check; cannot run in CI.
2. Confirm the `SECURITY__ENCRYPTION_KEY_PREVIOUS` rotation procedure suits how the key is stored on HACKTOP.
