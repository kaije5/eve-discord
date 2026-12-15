# Data retention

Authoritative source for retention periods, user data deletion and account unlinking.

Status: unlink behavior implemented (Phase 3); retention periods for market data and full account deletion are filled in Phase 7.

## Unlinking
`/eve-logout` asks for confirmation, then removes every character link of the Discord user. It keeps the account row, consent and delivery state, so a later login does not repeat the opt-in and alerts are not lost. Nothing else is deleted by it. The operation is idempotent. No credential exists to revoke because none is retained.

## Short-lived data
Login state and PKCE verifier live in Redis for at most `SECURITY__OAUTH_STATE_TTL_SECS` and are removed on first use.
