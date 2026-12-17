# Web API (browser sign-in and `/api/v1`)

Authoritative source for the browser-facing routes of EVE Companion. Decision: [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md). Login and session rules: [authentication](../security/authentication.md#browser-sign-in-and-sessions-p01-adr-0028). Configuration: `EVE_COMPANION__WEB__*` in [configuration](../operations/configuration.md).

Status: implemented in P01 slice 3. The web shell that uses these routes (`/app/`) arrives in slice 4; until then they can be exercised with a browser address bar or `curl`. Not run against a real EVE SSO or a real browser yet (see [project status](../project-status.md)).

## Availability
The routes exist only when `EVE_COMPANION__WEB__ENABLED=true`. When it is off, `/api/...` answers `404` like any unknown path and the EVE callback behaves exactly as before for Discord. Enabling web requires `EVE__REDIRECT_URI` on the same origin as `APP__PUBLIC_BASE_URL` (the login cookie must return with EVE's redirect) and a callback path outside `/api/`. Both are checked at start-up. Redis must be reachable: sessions live there, and a failing session store denies requests instead of allowing them.

## Routes
| Method and path | Purpose | Success | Failure |
|---|---|---|---|
| `GET /api/v1/session/login?return=/app/…` | Starts a browser sign-in. Sets the login cookie and redirects to EVE. `return` is optional; only a local path equal to or under `/app` is kept, anything else becomes `/app/`. | `303` to EVE | `429` page when more than 60 sign-ins start in a minute (one global bucket); `5xx` page |
| `GET {EVE__REDIRECT_URI path}` | The one EVE callback, shared with Discord login. A state started by the browser needs its login cookie and ends in a session; any other state is a Discord login as before. | Browser: `303` to the return target with the session cookie. Discord: the existing "linked" page | `400` page; a browser failure page never mentions Discord commands |
| `GET /api/v1/me` | The signed-in workspace: characters, whether Discord is connected, and the anti-forgery token. | `200` JSON | `401 unauthenticated` (a dead session also clears its cookie), `503 unavailable` (session store down; the cookie is kept) |
| `POST /api/v1/session/logout` | Ends this browser session. Does not unlink EVE characters or touch Discord. Idempotent. | `204`, cookie cleared | `403 forbidden` (wrong or missing `Origin`, missing or wrong `X-CSRF-Token`), `401`, `503` |
| any other `/api/…` | Reserved. | | `404 not_found` JSON |

`GET /api/v1/me` returns:
```json
{
  "workspace": { "id": "0123456789abcdef0123456789abcdef", "created_at_unix_ms": "1765000000000" },
  "characters": [ { "id": "2112625428", "name": "Test Pilot", "primary": true } ],
  "discord_connected": false,
  "csrf_token": "…64 hex characters…"
}
```
Ids are strings and the timestamp is UTC unix milliseconds as a string. The owner claim, the Discord user id and the session token are never returned. Errors are `{"error": "<code>"}` with the codes above and no other text.

## Cookies
| Cookie (https / plain http) | Holds | Lifetime |
|---|---|---|
| `__Host-eve_session` / `eve_session` | The session token (256 random bits; only its digest is stored) | `WEB__SESSION_TTL_SECS`, absolute |
| `__Host-eve_login` / `eve_login` | The browser binding of one sign-in attempt | `SECURITY__OAUTH_STATE_TTL_SECS`; cleared by the callback whatever the outcome |

Both are `Path=/; HttpOnly; SameSite=Lax`, host-only (no `Domain`), and `Secure` over https. `Lax` is required: EVE's redirect back is a cross-site top-level navigation and must carry the login cookie. Plain http (no `Secure`, no `__Host-` prefix) exists for local development only; production configuration rejects an http public URL.

## Request rules
- **Credential:** the session cookie only. No token in a URL, header or body, ever.
- **Origin and anti-forgery:** every state-changing request (`POST`) must send an `Origin` equal to the public origin and `X-CSRF-Token` equal to the `csrf_token` from `/api/v1/me`. The token is derived from the session cookie, so it needs no storage and another site cannot read it.
- **Caching:** every `/api` response, errors and fallbacks included, carries `Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`. Redirects and cookies of the callback are `no-store` too.
- **Isolation:** the actor is the workspace of the session. Nothing in a path, query or body selects another workspace; there is no route that takes a workspace id.

## Not in this slice
Static assets and the `/app/` fallback (slice 4), `/eve-dashboard` (slice 5), preferences and alert summaries (slice 6). No per-address rate limiting: sign-in starts share one global bucket because visitors are anonymous and no trusted client address exists. A flood can delay sign-ins for a minute but cannot fill the state store.
