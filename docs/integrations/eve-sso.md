# EVE SSO integration

Authoritative source for how the application uses EVE SSO (research lives in research/eve-sso.md).

Status: callback and code exchange implemented (Phase 3); live checks pending (Task 12 of the Phase 3 plan).

## Callback
`GET <path of EVE__REDIRECT_URI>?code&state` finishes a login. Invalid, expired or replayed state answers `400` before any call to EVE; an `error` parameter or a missing `code` burns the state and answers `400`; EVE or token failures answer `502` (or `400` when EVE rejects the login); a character linked to another Discord user answers `409`. Every reply is a small HTML page with `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, a `default-src 'none'` CSP and `nosniff`; it never echoes the code, the state or text from EVE. The success page names the Discord account being linked.
