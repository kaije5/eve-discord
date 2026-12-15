# Authentication

Authoritative source for the login flow, token handling and authorization checks.

Status: implemented (Phase 3). Live checks against the real EVE SSO and Discord are tracked in `docs/project-status.md` and are not yet verified.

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
11. The character is linked to the Discord user that owns the state, in one SQLite transaction. A character already linked to another user is refused and never overwritten. Relinking the same character is idempotent.
12. The callback answers with a small HTML page that names the Discord account being linked. Failure pages are actionable and carry no internal text.

An `error` parameter from EVE or a missing `code` also burns the state, so the user starts over.

## JWT rules
Signature from the JWKS key chosen by `kid`; algorithm pinned to RS256 (`none` and HMAC are rejected); issuer one of `login.eveonline.com`, `https://login.eveonline.com`, `https://login.eveonline.com/` (derived from the SSO base URL); `exp` required and in the future, checked against the injected clock; `aud` an array that contains our client id and `EVE Online`; `sub` of the form `CHARACTER:EVE:<digits>` with the id in `1..=i64::MAX`; a non-empty character name of bounded length. JWKS is cached for 5 minutes. An unknown `kid` triggers at most one refetch per 30 seconds. Metadata is cached for 1 hour.

## Scope policy
`EVE__SCOPES` is a space separated list, empty by default (identity only). The app requests no scope the code does not use. If EVE rejects a zero-scope login, the documented fallback is `publicData`; this is verified live in Task 12 of the Phase 3 plan.

## What is stored
Stored in SQLite: Discord user id, character id, character name, login time, consent and delivery state. Stored in Redis for at most the state TTL: the login state and PKCE verifier.
Not stored, not logged, not held in a type that implements a printing `Debug`: the authorization code, the access token, the refresh token, the client secret. They are dropped after identity validation ([ADR 0012](../adr/0012-oauth-credential-retention.md)).

## Authorization of interactions
Every command identifies the actor from the interaction. Button custom ids are `acct:{action}:{owner}:{nonce}` and are checked on every press with `authorize(custom_id, presser)`. A custom id is never proof of authorization: a press by another user gets a private refusal that names nobody, changes no state, and the wait continues. Buttons expire; an expired button changes nothing.
A user can read and change only their own data because every query is keyed by the Discord user id taken from the interaction.
