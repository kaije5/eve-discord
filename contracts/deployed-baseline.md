# Deployed baseline (G00.1)

Observed read-only on the production host on 2026-12-28. No secret values, hostnames or user data recorded.

## Running release

| Item | Value |
|---|---|
| Compose project | `eve-companion` (`companion`, `postgres` 17, `redis` 7.4), restart `unless-stopped` |
| Image | `ghcr.io/kaije5/eve-discord@sha256:220b14f7ca77e74f78ebb2a2dcf44af031df62fa557d1e063ef729f7ff4b1584` |
| Local image ID | `c56d08ce9512…` |
| Container created | 2026-12-22 23:05 CET, up since |
| Source commit | Not recorded in image labels. Dated after PR #39 (P07 industry) and before P06 colonies migration work of the same evening; map exactly in the rehearsal below. |

## Gap to the L02 reference (`5689385`)

- Applied `_sqlx_migrations`: versions `1, 2, 3, 10, 20`, all successful. Checksums equal the SHA-384 of `migrations/postgres/{0001_baseline,0002_market_data_type_category,0003_colonies,0010_industry,0020_finance}.sql` at L02.
- **Not applied:** `0030_planning`, `0031_planning_receipt_baseline`, `0040`–`0045` industry reference, observations, profiles, adoption, SDE check, job claims, and `0050_today`. Production lacks P08, L01 and L02.
- Database has 67 tables. Counts of workspaces and grants are small (1 and 1).
- Therefore the live Rust image is **older than the L02 reference**. The plan's rehearsal ("restored copy through L02") is required before cutover: restore a backup, apply 0030–0050 with the L02 image, run the comparison. Supported Rust fallback for the deployed schema (versions ≤ 20) is the currently deployed image digest above.

## Enabled features (values from the container environment)

`web`, `grants`, `inventory`, `contracts`, `logistics`, `industry`, `colonies`, `finance` = `true`. `APP__ENVIRONMENT=production`, `LOG_FORMAT=json`, market default region `10000002`.

Not set at deploy: `planning.*`, `industry.{plans,esi_sync,sde_recipes,skills,cost_data}_enabled`, `*_imports_enabled`, `*_reminders_enabled`, `logistics.dispatch_enabled`, `inventory.reservations_enabled`. Defaults apply (see config code).

Configured keys (names only): app, database (pool, retention days), discord (application id, dev guild, bot token), eve (client id, secret, scopes, redirect, user agent, compatibility date, ESI URL, timeout), market, redis (namespace, lease, retry, stream), security (encryption key, rate limit, OAuth state TTL), workers. No `ENCRYPTION_KEY_PREVIOUS`.

## Still open

- Discord command registration list on the live application (needs a Discord API call with the bot token; not done).
- Scheduled job rows (`scheduled_jobs`) and route inventory of the live process (`/readyz` not queryable: image has no `wget`/`curl`).
- Backup file location and last verified restore.
