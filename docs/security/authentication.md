# Authentication

Authoritative source for the login flow, token handling and authorization checks.

Status: Discord login implemented (Phase 3). Browser sign-in and sessions: service layer and stores in P01 slice 2; routes, cookies and anti-forgery checks in slice 3 (off unless `WEB__ENABLED=true`; see [web API](../integrations/web-api.md)). No web shell yet, and no live browser check. Live checks against the real EVE SSO and Discord are tracked in `docs/project-status.md` and are not yet verified.

## Login flow as built
The twelve steps of master prompt section 16:
1. The user runs `/eve-login`.
2. The command reads the Discord user id from the interaction (never from user input). The command rate limit applies first.
3. `AccountsService::begin_login` draws at least 128 bits of OS randomness for the OAuth state and a PKCE verifier (S256). Both calls are fallible; a failed RNG stops the login.
4. The state is stored in Redis (`OneTimeStore`, `SET NX PX`) with TTL `SECURITY__OAUTH_STATE_TTL_SECS` (default 600). The stored value holds the Discord user id and the PKCE verifier.
5. The reply is ephemeral and carries the EVE authorization URL.
6. EVE authenticates the character.
7. EVE redirects to the callback route, at the path of `EVE__REDIRECT_URI`.
8. The callback consumes the state atomically (`GETDEL`). A missing, unknown, expired, replayed, oversized or corrupt state answers `400` before any call to EVE.
9. The code is exchanged at the token endpoint from the cached metadata document, with `client_secret_basic` and the PKCE verifier. Redirects are not followed.
10. The returned JWT is validated (see below).
11. The character is linked to the Discord user that owns the state, in one database transaction. A character already linked to another user is refused and never overwritten. Relinking the same character is idempotent.
12. The callback answers with a small HTML page that names the Discord account being linked. Failure pages are actionable and carry no internal text.

An `error` parameter from EVE or a missing `code` also burns the state, so the user starts over.

## JWT rules
Signature from the JWKS key chosen by `kid`; algorithm pinned to RS256 (`none` and HMAC are rejected); issuer one of `login.eveonline.com`, `https://login.eveonline.com`, `https://login.eveonline.com/` (derived from the SSO base URL); `exp` required and in the future, checked against the injected clock; `aud` an array that contains our client id and `EVE Online`; `sub` of the form `CHARACTER:EVE:<digits>` with the id in `1..=i64::MAX`; a non-empty character name of bounded length. JWKS is cached for 5 minutes. An unknown `kid` triggers at most one refetch per 30 seconds. Metadata is cached for 1 hour.

## Scope policy
`EVE__SCOPES` is a space separated list, empty by default (identity only). The app requests no scope the code does not use. If EVE rejects a zero-scope login, the documented fallback is `publicData`; this is verified live in Task 12 of the Phase 3 plan.

## What is stored
Stored in PostgreSQL: Discord user id, character id, character name, login time, consent and delivery state. Stored in Redis for at most the state TTL: the login state and PKCE verifier.
Not stored, not logged, not held in a type that implements a printing `Debug`: the authorization code, the access token, the refresh token, the client secret. They are dropped after identity validation ([ADR 0012](../adr/0012-oauth-credential-retention.md)).

## Authorization of interactions
Every command identifies the actor from the interaction. Button custom ids are `acct:{action}:{owner}:{nonce}` and are checked on every press with `authorize(custom_id, presser)`. A custom id is never proof of authorization: a press by another user gets a private refusal that names nobody, changes no state, and the wait continues. Buttons expire; an expired button changes nothing.
A user can read and change only their own data because every query is keyed by the Discord user id taken from the interaction.

## Browser sign-in and sessions (P01, [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md))
The browser signs in with EVE SSO only; there is no Discord OAuth. The service layer implements:
1. `begin_web_login(return_to)` draws a state, a PKCE verifier and a separate browser binding. The one-time store keeps `weblogin:{state}` with the verifier, a SHA-256 digest of the binding and the return target, for `SECURITY__OAUTH_STATE_TTL_SECS`. The binding itself goes to the initiating browser (a short-lived `HttpOnly` cookie). The `weblogin:` key space is separate from the Discord `login:` one.
2. `complete_web_login(state, code, binding)` consumes the state first, then compares the binding digest, then calls EVE. An unknown, replayed, expired, oversized or foreign-browser attempt answers `InvalidOrExpiredLogin` and never reaches EVE; a wrong binding still burns the state.
3. The return target is accepted only as a local path equal to or under `/app`: no scheme or host, no `//`, backslash, `%`, `@`, `?`, `#`, control characters or `.`/`..` segments, at most 200 characters. Anything else becomes `/app/`.
4. The sign-in rules read the token's `owner` claim (it changes when a character moves to another EVE account). A new character creates a workspace. A matching owner opens the existing one. A different owner moves the character out of its old workspace into a new empty one for the new holder (the seller keeps their workspace, Discord attachment and data; if the character was their primary, their earliest remaining character becomes primary). A link made before owners were stored cannot sign in on the web: the user runs `/eve-login` once, which records the owner. A token without an owner claim cannot sign in on the web.
5. The session token is 256 random bits. Only its SHA-256 digest is stored, in Redis, with the workspace id and an absolute end 12 hours after creation. Use never extends it. `session_actor` denies an unknown, expired or oversized token, a session whose workspace no longer exists, and any session store failure (an error, never access). Signing out revokes one session and never touches linked characters. Account deletion revokes every session of the workspace first.
6. Discord `/eve-login` with a character that is already in a workspace without Discord attaches the Discord user to that workspace, but only when the Discord user has no workspace yet; otherwise the attempt is refused (`WorkspaceMergeRefused`) and nothing changes. A character owned by another Discord user is still refused, unless both owner claims are known and differ (a sold character), in which case it moves to the user who just proved control. Workspaces are never merged.

The owner value is stored in `accounts_characters.owner_hash`. It is not a credential, but it is never shown to users, logged or put in a metric label. Not yet verified against the real EVE SSO: that real tokens carry `owner` and that it changes on transfer (a documented EVE behavior); see the project status.

### HTTP layer (P01 slice 3)
Routes, cookies, headers and error codes are specified in [web API](../integrations/web-api.md). Security rules enforced there: the session cookie is the only credential (`__Host-` prefix, `HttpOnly`, `SameSite=Lax`, `Secure` over https, host-only); the EVE callback is shared with Discord, so a state started in a browser needs the matching login cookie and any other state is a Discord login; every `POST` needs an `Origin` equal to the public origin and an `X-CSRF-Token` derived from the session and compared in constant time; every `/api` response is `no-store`; a session store failure answers `503` and never grants access. Anonymous sign-in starts are limited per client address (20 a minute by default, Redis) and globally (60 a minute). The client address is the connection's peer address; `X-Forwarded-For` is believed only from proxies listed in `WEB__TRUSTED_PROXIES` and never by default ([web API](../integrations/web-api.md#rate-limits-on-sign-in-starts)).

### Discord to web handoff (P01 slice 5)
`/eve-dashboard` answers only with the plain `/app/` address. It never embeds a token, session or one-time code, so the Discord message is not a credential and Discord cannot be used to sign a browser in. Linking Discord to a web workspace still goes through `/eve-login` and the EVE owner check above.
