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
`SECURITY__ENCRYPTION_KEY` seals the EVE refresh tokens kept by the grants module ([ADR 0029](../adr/0029-credential-retention-and-grants-module.md)). The cipher is AES-256-GCM. The grant id, workspace and character are bound as associated data, so a ciphertext copied to another row does not open. The key id stored beside each ciphertext is the first four bytes of the SHA-256 of the key, as eight hex characters. It identifies a key and does not reveal it.

The key is used only when `EVE_COMPANION__GRANTS__ENABLED` is true. A process that holds a credential sealed with a key it does not have refuses to start. A wrong or missing key never produces a partial result: the credential is not opened, nothing is refreshed and the row is kept.

## Rotation
- Discord token: reset in the developer portal, update the environment, restart.
- EVE client secret: rotate in the EVE developer portal, update the environment, restart. Existing links stay valid because no token is kept.
- Encryption key: see [Key rotation](#key-rotation).

### Key rotation
1. Generate a new key: 32 random bytes, base64.
2. Set `SECURITY__ENCRYPTION_KEY` to the new key and `SECURITY__ENCRYPTION_KEY_PREVIOUS` to the old key. Restart. The previous key only decrypts. The two must differ.
3. The `grants.rotate_keys` job (Maintenance queue, hourly, 50 rows per run) re-seals every row that is not sealed with the current key. It re-checks the row before it writes, so a refresh or disconnect that happens at the same time wins. It does not change the grant status or generation.
4. Wait until the metric `grants_key_rows{state="old"}` is 0.
5. Remove `SECURITY__ENCRYPTION_KEY_PREVIOUS` and restart.

Removing the previous key before step 4 finishes makes the next start fail with an unknown key id. Put the previous key back to recover. A row that cannot be opened is counted and skipped by the job; it does not stop the other rows.

#### Go backend (G06.7B)
- The job is `grants.rotate_keys` on the Maintenance queue, schedule `grants-rotate-keys`, hourly, 50 rows per run, one at a time. Each run re-seals rows of another key and then sweeps owed purges; one failing does not skip the other.
- A row is re-sealed only while it still has the generation and the exact ciphertext it was read with. A refresh, a disconnect or a reconnect that lands in between wins and the row is skipped; the next run picks up what is left. Generation, status and features never change.
- A row that cannot be opened (a Go key this process lacks, a damaged value) is counted and passed over for the rest of the run, so it cannot hold up the rows behind it. A row sealed by the Rust backend (key id without the `g1-` prefix) is neither opened nor counted: the cutover leaves it for the player to connect again.
- Go does not refuse to start when a stored credential was sealed with a key it lacks (the Rust backend does). The row is left alone, every refresh for it fails closed, and the rotation counts it as `unreadable` without touching it. G06.6's rehearsal test `TestRehearsalGrantKeys` pins this behaviour. Whether Go should refuse the start as Rust does is an owner decision.
- Go has no `grants_key_rows` metric yet. To know when step 4 is done, look at the log line `credential key rotation ran` (counts only: `rewritten`, `skipped`, `unreadable`; it never carries a credential, a key or an id) until a run reports nothing, or count rows with `SELECT key_id, COUNT(*) FROM grants_grants GROUP BY key_id`.
- With grants off no schedule exists on an empty installation. A purge owed from an earlier configuration is finished at start and keeps the schedule, so a failing purge is retried hourly. Credentials are not re-sealed while grants are off unless that schedule exists; switch grants on, or keep the previous key, before removing it.
