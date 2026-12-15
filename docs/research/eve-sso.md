# EVE SSO research

Status: Phase 0, documentation only. Verified 2026-12-14 against `developers.eveonline.com` and the SSO metadata document. Classes: **Doc**, **Live**, **Assumed**, **Not found**. Nothing here has been tested live yet.

## Endpoints (Doc)
From `https://login.eveonline.com/.well-known/oauth-authorization-server`:

| Purpose | URL |
|---|---|
| Issuer | `https://login.eveonline.com` |
| Authorize | `https://login.eveonline.com/v2/oauth/authorize` |
| Token | `https://login.eveonline.com/v2/oauth/token` |
| Revoke | `https://login.eveonline.com/v2/oauth/revoke` |
| JWKS | `https://login.eveonline.com/oauth/jwks` (no `/v2`) |

Metadata also lists `code_challenge_methods_supported: ["S256"]` and token auth methods `client_secret_basic`, `client_secret_post`, `client_secret_jwt`.

Rule: read endpoints from the metadata document at startup (cache it), do not hardcode.

## Flows (Doc)
- Authorization code with client secret: "suitable for web applications that can securely store the client secret on the server side." Token request authenticates with HTTP Basic (client ID and secret). [SSO docs](https://developers.eveonline.com/docs/services/sso/)
- PKCE: aimed at apps that cannot hold a secret. Token request sends `grant_type`, `code`, `code_verifier`, `client_id`, no secret.
- **Not found:** whether PKCE may be added to the confidential flow. Metadata advertises S256, and our spec asks for PKCE "if supported". Treat as an **Assumed** capability until the live test.
- The docs' Python sample uses `urlsafe_b64encode` for Basic auth. Standard Base64 is what RFC 7617 requires. Do not copy that sample.

## Redirect URIs
- "The redirect URL must be registered with the application. Any other URL will be rejected." (Doc)
- **Not found:** localhost allowed, HTTPS required, number of URLs, exact-match rules. Must be checked in the registration form or live.

## JWT validation (Doc)
- RS-signed access token. Fetch keys from `jwks_uri`, select by `kid`. Cache (sample uses 5 minutes) and refetch on unknown `kid`.
- Issuer: docs say `https://login.eveonline.com/` (trailing slash), also allow `login.eveonline.com`, and recommend accepting both. The metadata issuer has no trailing slash. **Accept all three forms; reject others.** The docs' own sample contains an apparent typo (`logineveonline.com`); do not copy it.
- Audience: array containing our `client_id` **and** the literal `"EVE Online"`. Require both.
- `exp`: validate. Token lifetime in seconds is **not stated**; read it from the token response at runtime.
- `sub`: `CHARACTER:EVE:<character-id>`. Parse the numeric ID; reject any other shape.
- Claims used: `sub`, `name`, `scp`. `owner` **not found**.
- Metadata lists `id_token_signing_alg_values_supported: ["HS256"]`, which conflicts with "RSA key" for access tokens. Pin the algorithm to what the JWKS key declares and reject `none` and HMAC. Resolve the conflict in the live test.

## Refresh tokens
- "Long-lived and can be used to obtain new access tokens indefinitely, as long as the user has not revoked the application's access." No lifetime figure. (Doc)
- **Not found:** rotation on use, exact refresh request format. Design as if rotation may happen: store the new refresh token atomically when one is returned (spec §11.6 already requires this).

## Scopes
- Apps can only request scopes assigned at registration; the user must consent to all requested scopes. (Doc)
- **Not found:** whether a login with zero scopes works as identity-only.
- MVP impact: public market data needs no token. Login only links a Discord user to a character. If a no-scope login is unsupported, request the smallest harmless scope and **do not retain the refresh token** (spec §11.6).

## Revocation
- Endpoint `https://login.eveonline.com/v2/oauth/revoke`. Request and response format **not found**.

## State and CSRF (Doc)
- The app must verify the returned `state` equals the one it sent. We use a random value of at least 128 bits in Redis, single use, bound to the Discord user, short TTL (spec §16).

## Developer License Agreement constraints
Source: [license](https://developers.eveonline.com/license-agreement). Must be signed before registering an app.
- Non-commercial only (§1.13); no fees for access and no monetization (§4.1). Voluntary donations only to offset costs (§4.4b).
- No tracking of player information or activity without the player's knowledge and consent (§2.3c). Our flow shows what is linked and requires explicit login and `/eve-test-notification` opt-in.
- CCP may limit call frequency (§2.5) and terminate for convenience (§6.4).

## Not read
- `https://developers.eveonline.com/applications` (needs login): the registration form fields, callback limits and scope declaration UI.
- SSO rate limits: not documented on the pages read.

## Live verification needed
1. Does `http://localhost:<port>/callback` work as a redirect for dev?
2. Does PKCE S256 work alongside a client secret?
3. Is a zero-scope login accepted?
4. Is the refresh token rotated on use?
5. Access-token lifetime, and the actual `iss` value in issued tokens.
6. Revoke request and response format.

## Phase 3 live status
Live (2026-12-15): the real metadata document at `https://login.eveonline.com/.well-known/oauth-authorization-server` parses, and the authorization endpoint accepts being built into a URL with `code_challenge_method=S256` and no scope (test `live_sso.rs`, which only builds the URL; it does not log in). Every other item of the live checklist is still open and recorded in `docs/project-status.md`; none counts as verified.
