# Capability inventory at the L02 reference (G00.3)

Source commit `568938508285aac9120ea6911425753304bb5525`. Generated from `apps/companion/src`, `modules/`, `crates/`, `migrations/` and `apps/web/src/api.ts` with the commands below. Each row needs a scenario in `coverage.csv` before its module is ported. Gaps listed under "Open" are not yet scenario-mapped.

## Entry points

- **Process:** `companion` takes no arguments. Any argument is refused (`apps/companion/src/main.rs`). No other CLI exists; backup and restore are `scripts/backup.sh` and `scripts/restore.sh`.
- **Probes:** `/healthz`, `/readyz`, `/metrics` (reserved paths, `http.rs`).
- **Monitoring (private, admin-authorised):** `/api/v1/monitoring/{overview,markets,alerts,notifications,history,incidents}`.
- **Web assets:** `/app`, `/app/`, `/app/{*path}`; unmatched `/api/{*rest}` answers JSON error.
- **Sign-in:** `GET /auth/callback` (browser redirect; the path is the configured redirect URI's path), `GET /api/v1/session/login` (redirect), `POST /api/v1/session/logout`, `GET /api/v1/me`.

## HTTP API (`/api/v1`)

Every route and method is a row of [`http/routes.csv`](http/routes.csv) (60 rows plus the web assets and the two fallbacks) and an operation of [`http/v1.openapi.yaml`](http/v1.openapi.yaml). Go tests fail when the Rust routers, the inventory and the description disagree (`internal/routecheck`). `frozen` rows (sign-in, session, Today, snooze, stock) have complete schemas and golden examples in `cases/http/`; `inventoried` rows keep method and path and freeze their bodies before their module is ported. Methods per route, the monitoring reads and the routes the earlier list omitted (`stock/manual/{id}`, `stock/aliases/{location_id}`, `stock/floors/{type_id}`, `obligations/{id}`, `finance/{kind}/{id}`, `planning/goals/{goal}/lines/{line}/replan`) are in the inventory.

There is no HTTP route for a market quote or inventory availability alone: quotes are in-process (`cases/market-quote/`), availability is read through `GET /api/v1/stock`.

## Job messages

[`messages/registry.json`](messages/registry.json) lists the 15 job types with queue, schema version, payload schema and example envelope. A test fails when a Rust `JOB_TYPE` is missing from it.

## Discord commands (poise)

`eve-login`, `eve-logout`, `eve-profile`, `eve-dashboard`, `eve-help`, `eve-trips`, `eve-test-notification`, `eve-delete-account`, `eve-market-price-alert`, `eve-market-average-alert`, `eve-list-alerts`, `eve-pause-alert`, `eve-resume-alert`, `eve-delete-alert`. Plus component interactions (ownership checked per callback), user installs, DM and guild contexts. Verify registration payloads in G03.4 and G06.2.

## Scheduled work

Schedule keys in `scheduled_jobs`: `colonies-reminders`, `contracts-reminders`, `grants-rotate-keys`, `industry-cost-refresh`, `industry-recipe-check`, `monitoring-sample`, `retention`, plus market refresh and alert schedules from `wiring::prepare_market_schedules`. Recreated from durable settings at cutover (plan G07).

## Configuration (`EVE_COMPANION__SECTION__KEY`)

Sections: `app`, `database`, `redis`, `workers`, `security`, `eve`, `discord`, `web`, `market`, `grants`, `inventory`, `contracts`, `logistics`, `industry`, `colonies`, `finance`, `planning`.

Feature flags (disabled behavior must be tested): `web.enabled`, `grants.enabled`, `inventory.{enabled,reservations_enabled}`, `contracts.{enabled,imports_enabled,reminders_enabled}`, `logistics.{enabled,dispatch_enabled}`, `industry.{enabled,plans_enabled,esi_sync_enabled,sde_recipes_enabled,skills_enabled,cost_data_enabled}` with `formula_checked_version`, `colonies.{enabled,reminders_enabled}` with `schematics_file`, `finance.{enabled,imports_enabled}`, `planning.{enabled,suggestions_enabled}`.

Secrets (redaction tests required): `discord.bot_token`, `eve.client_secret`, `security.encryption_key`, `security.encryption_key_previous`, `database.url`, `redis.url`.

## Persistence

PostgreSQL migrations in `migrations/postgres/` (`0001_baseline.sql` through `0051_market_data_confirmed_at.sql`; the 23 files directly in `migrations/` are the legacy SQLite history), one shared history ([ADR 0033](../docs/adr/0033-postgresql-and-checked-sql.md)). Checked SQL manifest: 523 entries at the baseline. Redis namespace `redis.key_namespace`; must be rebuildable from PostgreSQL.

## Data lifecycle

Account deletion (`/eve-delete-account`, owner transfer, removal), grant purge (`grants_pending_purges`), pending removals (`accounts_pending_removals`), retention job and per-class retention days (`database.*_retention_days`), key rotation (`grants-rotate-keys`).

## Open (not yet mapped to scenarios)

- Response bodies of the `inventoried` routes (frozen module by module); error body shapes of those routes.
- Embed and component payloads for each Discord interaction.
- Disabled-module responses for each flag combination.
- Private administration beyond monitoring reads.
- Live-check items (ESI, Discord) tracked in [project status](../docs/project-status.md).
