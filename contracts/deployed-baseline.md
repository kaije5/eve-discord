# Deployed baseline (G00.1)

> **Updated 2026-12-28 17:36 CET: production now runs `v0.1.0-rc.6` (L02), commit `d9a2d1e`, image `ghcr.io/kaije5/eve-discord@sha256:5fed9a9624801cb0141d14907061af58085337006fdd4d1840d8cf6ee796539e`.** Migrations 1, 2, 3, 10, 20, 30, 31, 40–45, 50 are applied, all successful. The rc.5 description below is the pre-upgrade state. Pre-switch backup: `companion-20261228T162423Z.dump` (checksum verified). rc.5 fallback digest: `sha256:220b14f7…`; rollback is restore-only.

Observed read-only on the production host on 2026-12-28. No secret values, hostnames or user data recorded.

## Running release

| Item | Value |
|---|---|
| Compose project | `eve-companion` (`companion`, `postgres` 17, `redis` 7.4), restart `unless-stopped` |
| Image | `ghcr.io/kaije5/eve-discord@sha256:220b14f7ca77e74f78ebb2a2dcf44af031df62fa557d1e063ef729f7ff4b1584` |
| Local image ID | `c56d08ce9512…` |
| Container created | 2026-12-22 23:05 CET, up since |
| Source | Tag `v0.1.0-rc.5` = commit `b62d9df` (2026-12-22 22:40 CET), the latest tag. Container created 25 minutes later. Its `migrations/postgres/` holds exactly versions 1, 2, 3, 10, 20, matching the database. Digest-to-tag mapping rests on this timing and schema match; confirm against the release workflow log. |

## Gap to the L02 reference (`5689385`), 34 commits after `v0.1.0-rc.5`

- Applied `_sqlx_migrations`: versions `1, 2, 3, 10, 20`, all successful. Checksums equal the SHA-384 of `migrations/postgres/{0001_baseline,0002_market_data_type_category,0003_colonies,0010_industry,0020_finance}.sql` at L02.
- **Not applied:** `0030_planning`, `0031_planning_receipt_baseline`, `0040`–`0045` industry reference, observations, profiles, adoption, SDE check, job claims, and `0050_today`. Production lacks P08, L01 and L02.
- Database has 67 tables. Counts of workspaces and grants are small (1 and 1).
- Therefore the live Rust image is **older than the L02 reference**. The plan's rehearsal ("restored copy through L02") is required before cutover: restore a backup, apply 0030–0050 with the L02 image, run the comparison. Supported Rust fallback for the deployed schema (versions ≤ 20) is the currently deployed image digest above.

## Enabled features (values from the container environment)

`web`, `grants`, `inventory`, `contracts`, `logistics`, `industry`, `colonies`, `finance` = `true`. `APP__ENVIRONMENT=production`, `LOG_FORMAT=json`, market default region `10000002`.

Not set at deploy: `planning.*`, `industry.{plans,esi_sync,sde_recipes,skills,cost_data}_enabled`, `*_imports_enabled`, `*_reminders_enabled`, `logistics.dispatch_enabled`, `inventory.reservations_enabled`. Defaults apply (see config code).

Configured keys (names only): app, database (pool, retention days), discord (application id, dev guild, bot token), eve (client id, secret, scopes, redirect, user agent, compatibility date, ESI URL, timeout), market, redis (namespace, lease, retry, stream), security (encryption key, rate limit, OAuth state TTL), workers. No `ENCRYPTION_KEY_PREVIOUS`.

## Scheduled rows (`scheduled_jobs`, read from the database)

| Key | Interval |
|---|---|
| `colonies-reminders`, `contracts-reminders` | 5 min |
| `monitoring-sample` | 1 min |
| `retention` | 10 min |
| `grants-rotate-keys` | 1 h |
| `grants-sync:<id>:assets` | 1 h |
| `grants-sync:<id>:colonies`, `…:contracts` | 15 min |
| `grants-sync:<id>:wallet` | 30 min |
| `sde-sync` | 24 h |

No market refresh rows exist yet (no active alerts on this deployment).

## Discord commands

Registered from code, not stored elsewhere: `crates/platform-discord/src/service.rs` registers the poise command list globally or in the dev guild. The command list in [capabilities.md](capabilities.md) is the repo's definition. A live-API comparison is a G06.2 check, not a G00 blocker.

## Still open

- Backup: `backups/` in the project checkout (git-ignored, mode 0600). Verified 2026-12-28; off-host copy still open.
- Confirm the image digest against the release workflow log for `v0.1.0-rc.5`.
