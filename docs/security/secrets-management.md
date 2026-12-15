# Secrets management

Authoritative source for secret storage, encryption keys, rotation and log redaction.

Status: implemented for Phase 3 secrets; credential retention does not exist yet.

## Secrets
| Secret | Source | Handling |
|---|---|---|
| Discord bot token | environment (`EVE_COMPANION__DISCORD__TOKEN`) | `secrecy` type; never in logs, errors or `Debug`; a refused token stops start-up with a message that does not contain it |
| EVE client secret | environment | `secrecy` type; used only for HTTP Basic on the token request |
| Encryption key | environment | Present in configuration but **unused**: no feature retains a credential (ADR 0012) |
| OAuth authorization code, access token, refresh token | EVE | Never stored or logged; dropped after identity validation |
| OAuth state, PKCE verifier | generated | Redis only, for at most the state TTL; never logged |

Configuration errors name the key, never the value. `.env` files and real secrets are never committed; `.env.example` holds placeholders only.

## Encryption key
The key stays unused until a feature needs to retain a credential (for example an authenticated ESI feature). At that point an authenticated cipher is added, with a key id stored beside each ciphertext so keys can rotate.

## Rotation
- Discord token: reset in the developer portal, update the environment, restart.
- EVE client secret: rotate in the EVE developer portal, update the environment, restart. Existing links stay valid because no token is kept.
- Encryption key (once used): add a new key id, re-encrypt in a migration job, then retire the old key.
