# EVE SSO integration

Authoritative source for how the application uses EVE SSO (research lives in research/eve-sso.md).

Status: implemented (Phase 3). Live checks against the real SSO (zero-scope login, PKCE with `client_secret_basic`) are pending, see `docs/project-status.md`.

## Callback
`GET <path of EVE__REDIRECT_URI>?code&state` finishes a login. Invalid, expired or replayed state answers `400` before any call to EVE; an `error` parameter or a missing `code` burns the state and answers `400`; EVE or token failures answer `502` (or `400` when EVE rejects the login); a character linked to another Discord user answers `409`. Every reply is a small HTML page with `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, a `default-src 'none'` CSP and `nosniff`; it never echoes the code, the state or text from EVE. The success page names the Discord account being linked.

## Endpoints and validation
Authorization, token and JWKS endpoints come from the metadata document at `https://login.eveonline.com/.well-known/oauth-authorization-server` (cached 1 hour). The client refuses metadata that does not list `S256` among `code_challenge_methods_supported`, because an issuer that ignores the challenge would turn PKCE off silently. The token request uses HTTP Basic (standard Base64), PKCE S256, no redirect following and a `User-Agent`. JWT rules, scope policy and storage are in [authentication](../security/authentication.md). Failure mapping: EVE `4xx` on the token request is a rejected login, `5xx`, timeouts and network errors are transient, malformed bodies are upstream protocol errors; the user sees an actionable page in each case and starts over, because the state is already consumed.

## The `owner` claim (P01)
The identity token carries an `owner` claim that identifies the EVE account holding the character and changes when the character is transferred to another account. `platform-eve` returns it as `VerifiedIdentity::owner_hash` (optional, at most 100 printable characters; a non-string, empty, oversized or control-character value invalidates the token). It is the only addition to what login reads; no refresh token or access token is kept. See [authentication](../security/authentication.md#browser-sign-in-and-sessions-p01-adr-0028).
