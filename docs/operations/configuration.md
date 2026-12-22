# Configuration

Authoritative source for every configuration key. Status: implemented in Phase 1 (`apps/companion/src/config`).

Variables are named `EVE_COMPANION__<SECTION>__<KEY>`. A `.env` file in the working directory is read if it exists (parent directories are not searched); real environment variables take precedence. The file is read without changing the process environment. A malformed line rejects the whole file at start-up with its line number, never its content. Copy `.env.example` to start.

Rules:
- Loading fails at startup on a missing required key, an invalid value, or an unknown `EVE_COMPANION__` key (so typos are caught).
- Empty and whitespace-only values count as unset.
- Error messages name the key and never include the value.
- Secrets are held in redacting types and never appear in logs or `Debug` output.
- There are no insecure production defaults: required secrets have no default, and `production` rejects `http` URLs.

| Variable | Type | Default | Required | Notes |
|---|---|---|---|---|
| `EVE_COMPANION__APP__ENVIRONMENT` | enum | none | yes | `development`, `test` or `production`. Required so a forgotten value cannot relax the rules; production requires https for every public URL. |
| `EVE_COMPANION__APP__BIND_ADDR` | socket address | 127.0.0.1:8080 | no | Address the HTTP server binds to. |
| `EVE_COMPANION__APP__PUBLIC_BASE_URL` | URL | none | yes | Externally reachable base URL, for example the Tailscale Funnel address. |
| `EVE_COMPANION__APP__LOG_FORMAT` | enum | json | no | `json` or `pretty`. |
| `EVE_COMPANION__APP__LOG_LEVEL` | string | info | no | `trace`, `debug`, `info`, `warn` or `error`. |
| `EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS` | seconds | 30 | no | How long shutdown waits for in-flight requests. |
| `EVE_COMPANION__DISCORD__APPLICATION_ID` | u64 | none | yes | Discord application ID (non-zero). |
| `EVE_COMPANION__DISCORD__BOT_TOKEN` | secret | none | yes | Bot token. Never logged. |
| `EVE_COMPANION__DISCORD__DEV_GUILD_ID` | u64 | unset | no | Guild for instant command registration in development. |
| `EVE_COMPANION__EVE__CLIENT_ID` | string | none | yes | EVE developer application client ID. |
| `EVE_COMPANION__EVE__CLIENT_SECRET` | secret | none | yes | EVE developer application client secret. Never logged. |
| `EVE_COMPANION__EVE__REDIRECT_URI` | URL | none | yes | OAuth redirect URI registered with the EVE application. |
| `EVE_COMPANION__EVE__SCOPES` | space-separated list | empty | no | EVE scopes requested at login. Empty means identity only (no ESI access, no token kept). At most 20; letters, digits, `.`, `_`, `-`. If EVE rejects a login without scopes, use `publicData`. |
| `EVE_COMPANION__EVE__ESI_BASE_URL` | URL | https://esi.evetech.net | no | ESI base URL. |
| `EVE_COMPANION__EVE__USER_AGENT` | string | eve-companion/<version> | in production | `User-Agent` for ESI. Add an app name, version and contact. In `production` it must contain an email address or an `http(s)://` URL, or start-up fails. |
| `EVE_COMPANION__EVE__COMPATIBILITY_DATE` | date | 2026-12-01 | no | Sent as `X-Compatibility-Date` (`YYYY-MM-DD`). |
| `EVE_COMPANION__EVE__REQUEST_TIMEOUT_SECS` | seconds | 30 | no | Timeout for ESI and SSO requests. |
| `EVE_COMPANION__DATABASE__URL` | secret URL | none | yes | `postgres://user:password@host:port/database`. Contains the password: redacted in `Debug`, never logged, and never repeated in an error. A wrong password, host or database fails startup with a generic message. |
| `EVE_COMPANION__DATABASE__MAX_CONNECTIONS` | integer | 10 | no | Pool size (positive). Keep it below the server's `max_connections` minus other clients. |
| `EVE_COMPANION__DATABASE__ACQUIRE_TIMEOUT_MS` | milliseconds | 5000 | no | How long a caller waits for a pooled connection, and the limit for opening one. |
| `EVE_COMPANION__DATABASE__STATEMENT_TIMEOUT_MS` | milliseconds | 30000 | no | Server-side limit per statement; a longer one is cancelled. |
| `EVE_COMPANION__DATABASE__LOCK_TIMEOUT_MS` | milliseconds | 5000 | no | Server-side limit for waiting on a row lock; expiry rolls the transaction back as retryable. |
| `EVE_COMPANION__DATABASE__IDLE_IN_TRANSACTION_TIMEOUT_MS` | milliseconds | 30000 | no | Server ends a session whose transaction sits open without running a statement, so a stuck caller cannot hold locks. |
| `EVE_COMPANION__DATABASE__SNAPSHOT_RETENTION_DAYS` | days | 30 | no | Snapshots of markets nobody holds are removed this long after they were fetched. See [data retention](../security/data-retention.md). |
| `EVE_COMPANION__DATABASE__HISTORY_RETENTION_DAYS` | days | 365 | no | Daily history retention; never below the longest `MARKET__SUPPORTED_PERIODS_DAYS` window. |
| `EVE_COMPANION__DATABASE__JOB_RETENTION_DAYS` | days | 14 | no | Finished jobs (outbox rows and execution records) are removed this long after publication. Unfinished jobs and compact success keys are retained indefinitely. |
| `EVE_COMPANION__DATABASE__EVENT_RETENTION_DAYS` | days | 90 | no | Finished alert crossings, notification records and deleted alerts are removed after this. Unfinished deliveries and each live alert's newest crossing are kept. |
| `EVE_COMPANION__REDIS__URL` | secret URL | none | yes | `redis://` or `rediss://` URL with a host and an optional numeric port; validated at startup (a malformed URL fails with the key name only). May contain a password, never logged. |
| `EVE_COMPANION__REDIS__KEY_NAMESPACE` | string | eve | no | Prefix for all keys and streams. |
| `EVE_COMPANION__REDIS__STREAM_MAX_LEN` | integer | 10000 | no | Approximate maximum entries kept in the dead-letter stream. Job streams are never trimmed: an entry leaves a stream only when it is acknowledged, and `WORKERS__BACKPRESSURE_LIMIT` caps how much work is published. |
| `EVE_COMPANION__REDIS__RETRY_MAX_ATTEMPTS` | integer | 5 | no | Attempts for Redis operations. |
| `EVE_COMPANION__REDIS__LEASE_TTL_SECS` | seconds | 60 | no | Lease lifetime without renewal. Must not exceed `WORKERS__RECLAIM_IDLE_SECS`. |
| `EVE_COMPANION__WORKERS__GLOBAL_CONCURRENCY` | integer | 16 | no | Maximum concurrently executing jobs. |
| `EVE_COMPANION__WORKERS__EXECUTION_TIMEOUT_SECS` | seconds | 60 | no | Default job timeout. |
| `EVE_COMPANION__WORKERS__MAX_ATTEMPTS` | integer | 5 | no | Attempts before dead-lettering. |
| `EVE_COMPANION__WORKERS__SCHEDULER_INTERVAL_SECS` | seconds | 5 | no | How often the scheduler looks for due work. |
| `EVE_COMPANION__WORKERS__RETRY_BASE_SECS` | seconds | 5 | no | First retry delay; doubles per attempt. Must not exceed `RETRY_MAX_SECS`. |
| `EVE_COMPANION__WORKERS__RETRY_MAX_SECS` | seconds | 600 | no | Upper bound for any retry delay. |
| `EVE_COMPANION__WORKERS__RECLAIM_IDLE_SECS` | seconds | 120 | no | A pending message idle this long is reclaimed. Must be greater than `EXECUTION_TIMEOUT_SECS`. |
| `EVE_COMPANION__WORKERS__OUTBOX_BATCH_SIZE` | integer | 100 | no | Outbox rows published per dispatcher pass. |
| `EVE_COMPANION__WORKERS__OUTBOX_POLL_INTERVAL_MS` | milliseconds | 500 | no | How often the dispatcher looks for pending outbox rows. |
| `EVE_COMPANION__WORKERS__BACKPRESSURE_LIMIT` | integer | 5000 | no | Outstanding entries per stream at which the scheduler and dispatcher hold back new work. |
| `EVE_COMPANION__MARKET__DEFAULT_REGION_ID` | integer | 10000002 | no | Region used when a command omits one (The Forge). |
| `EVE_COMPANION__MARKET__SUPPORTED_PERIODS_DAYS` | comma list | 7,14,30,90 | no | Historical windows users may choose, 1 to 365 days each. |
| `EVE_COMPANION__MARKET__FRESHNESS_LIMIT_SECS` | seconds | 900 | no | Older observations are stale and never trigger alerts. |
| `EVE_COMPANION__MARKET__ALERT_COOLDOWN_SECS` | seconds | 1800 | no | Minimum time between notifications for one alert; copied into each alert when it is created. Crossings inside it are recorded and not sent. |
| `EVE_COMPANION__MARKET__MAX_ALERTS_PER_USER` | integer | 25 | no | Alerts per user that are active or paused. |
| `EVE_COMPANION__MARKET__ORDERS_REFRESH_SECS` | seconds | 300 | no | Refresh interval of each subscribed market's orders. Minimum 300, the ESI cache time. |
| `EVE_COMPANION__MARKET__TOKEN_RESERVE` | integer | 600 | no | ESI rate-limit tokens kept unused per group so interactive requests are never starved. |
| `EVE_COMPANION__MARKET__SDE_SYNC_INTERVAL_SECS` | seconds | 86400 | no | How often the SDE catalog is checked for a new release. |
| `EVE_COMPANION__SECURITY__ENCRYPTION_KEY` | secret | none | yes | Base64 of exactly 32 bytes (`openssl rand -base64 32`). Keep outside the repository and out of the database; keep it apart from the backups. |
| `EVE_COMPANION__SECURITY__ENCRYPTION_KEY_PREVIOUS` | secret | none | no | Only during a key rotation: the key that was current before. Same format as `ENCRYPTION_KEY`, must differ from it, and is used only to read credentials sealed with it. See [key rotation](../security/secrets-management.md#key-rotation). |
| `EVE_COMPANION__SECURITY__OAUTH_STATE_TTL_SECS` | seconds | 600 | no | Lifetime of an OAuth state value. |
| `EVE_COMPANION__SECURITY__COMMAND_RATE_LIMIT_PER_MINUTE` | integer | 30 | no | Commands per user per minute. |
| `EVE_COMPANION__WEB__ENABLED` | `true` or `false` | false | no | Serves browser sign-in and the `/api/v1` routes ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)). Needs `EVE__REDIRECT_URI` on the same origin as `APP__PUBLIC_BASE_URL`, with a path outside `/api/`. Redis must be available (sessions live there). Off leaves the Discord bot exactly as before. |
| `EVE_COMPANION__WEB__SESSION_TTL_SECS` | seconds | 43200 | no | Absolute lifetime of a browser session; use never extends it. At most 604800. Changing it affects new sessions only. |
| `EVE_COMPANION__WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE` | integer | 20 | no | Sign-in starts (`GET /api/v1/session/login`) per client address per minute, counted in Redis (fixed one-minute windows from the system clock). IPv4 addresses count one by one and IPv6 addresses by their /64 network. Applies on top of the global limit of 60 starts a minute, which a refused address does not use up. Only with web enabled. |
| `EVE_COMPANION__WEB__TRUSTED_PROXIES` | comma-separated IPs or CIDR ranges | empty | no | Reverse proxies whose `X-Forwarded-For` header is believed when counting sign-in starts, for example `127.0.0.1,10.0.0.0/8`. At most 16 entries; `0.0.0.0/0` and `::/0` are rejected. Empty means no forwarded header is trusted and the address of the connection is used. For a request from a listed proxy the client is the nearest address in the header, read from the right, that is not itself a listed proxy; an unreadable or missing header counts the request against the proxy's own address. The address is used only to count requests, never to identify or authorize anyone. See [deployment](deployment.md#client-addresses-behind-a-proxy). |
| `EVE_COMPANION__WEB__ASSETS_DIR` | directory | `web` | no | Built web shell (`apps/web/dist`), loaded once at start when web is enabled and served under `/app/`. Start-up fails when the directory or its `index.html` is missing. The container image copies the build to `/app/web`. The EVE redirect path must not be `/app` or under `/app/`. |
| `EVE_COMPANION__GRANTS__ENABLED` | `true` or `false` | false | no | Lets a signed-in player grant scoped EVE permissions that are kept, encrypted with `SECURITY__ENCRYPTION_KEY` ([ADR 0029](../adr/0029-credential-retention-and-grants-module.md)). Requires `WEB__ENABLED=true`. Start-up fails when a stored credential was sealed with a key that is neither the current nor the previous key. Off keeps login exactly as before: no token is kept and no grant route, job or callback routing exists. |
| `EVE_COMPANION__INVENTORY__ENABLED` | `true` or `false` | false | no | Serves the stock routes (manual stock, location aliases, stock floors, reservations) and erases stock with its workspace ([ADR 0030](../adr/0030-inventory-and-reservations.md)). Requires `WEB__ENABLED=true`. Syncing ESI assets additionally needs `GRANTS__ENABLED=true` and the player's consent to the `assets` feature; without grants only manual stock exists. Off registers no route, job or asset source; migration `0019` stays applied. |
| `EVE_COMPANION__INVENTORY__RESERVATIONS_ENABLED` | `true` or `false` | true | no | Accepts new reservations through the kernel port. `false` refuses new ones with a "switched off" error and keeps existing ones readable, releasable and consumable. |
| `EVE_COMPANION__CONTRACTS__ENABLED` | `true` or `false` | false | no | Serves the obligation routes (`/api/v1/obligations`), appraises item exchanges, runs deadline reminders and erases obligations with their workspace ([ADR 0031](../adr/0031-contracts-and-obligations.md)). Requires `WEB__ENABLED=true`. Importing ESI contracts additionally needs `GRANTS__ENABLED=true` and the player's consent to the `contracts` feature; without grants only manual obligations exist. Off disables the route, sync and periodic maintenance; migrations `0020` and `0021` stay applied and the deletion hooks and reminder handler stay registered. |
| `EVE_COMPANION__CONTRACTS__IMPORTS_ENABLED` | `true` or `false` | true | no | Registers the contracts sync source. `false` stops new imports and the consent for the `contracts` feature; stored obligations stay readable until grant disconnect, character removal or workspace deletion purges them. |
| `EVE_COMPANION__CONTRACTS__REMINDERS_ENABLED` | `true` or `false` | true | no | Sends private deadline reminders (24 hours and 2 hours before a deadline). `false` queues and sends nothing. Independent of imports. Market-demand repair continues while the module is enabled. |
| `EVE_COMPANION__FINANCE__ENABLED` | `true` or `false` | false | no | Serves the finance routes (`/api/v1/finance`) and erases finance records with their workspace ([ADR 0036](../adr/0036-finance.md)). Requires `WEB__ENABLED=true`. Importing the wallet additionally needs `GRANTS__ENABLED=true` and the player's consent to the `finance` feature (scope `esi-wallet.read_character_wallet.v1`); without grants only manual records exist. Off disables the routes and the wallet source; migration `0020` stays applied and the deletion hooks stay registered. |
| `EVE_COMPANION__FINANCE__IMPORTS_ENABLED` | `true` or `false` | true | no | Registers the wallet sync source. `false` stops new imports and new consent for the `finance` feature while manual records keep working; imported rows stay readable until grant disconnect, character removal or workspace deletion purges them. Independent of manual operation. |
| `EVE_COMPANION__LOGISTICS__ENABLED` | `true` or `false` | false | no | Serves the trip routes (`/api/v1/trips`, `/api/v1/trip-lines`) and `/eve-trips` ([ADR 0032](../adr/0032-trips-and-custody.md)). Requires `WEB__ENABLED=true` and `INVENTORY__ENABLED=true`, because an outbound line reserves stock. Off registers no route or command; migrations `0022` and `0023` stay applied and the eraser and character-removal hooks stay registered. |
| `EVE_COMPANION__LOGISTICS__DISPATCH_ENABLED` | `true` or `false` | true | no | Accepts new trips, lines and allocations. `false` pauses dispatch with a "switched off" error and keeps the manifest and custody history readable; collecting, delivering, resolving custody and cancelling still work. |
| `EVE_COMPANION__LOGISTICS__EXIT_STALE_AFTER_MINUTES` | positive integer | 240 | no | Age after which a manually reported exit counts as stale. Only a trip leg with recorded wormhole crossings needs a fresh exit; a stale exit then blocks allocation and outbound collection. |
| `EVE_COMPANION__INDUSTRY__ENABLED` | `true` or `false` | false | no | Builds the manufacturing plan service ([ADR 0035](../adr/0034-industry-plans.md)). Requires `INVENTORY__ENABLED=true`, because a plan reserves its inputs. No web route or command exists yet (see [industry](../integrations/industry.md)); off keeps migration `0010` applied and the eraser and character-removal hooks registered. |
| `EVE_COMPANION__INDUSTRY__PLANS_ENABLED` | `true` or `false` | true | no | Accepts new plans. `false` freezes planning with a "frozen" error; installing, delivering, cancelling and reading still work and no reserved or installed input is released. |
| `EVE_COMPANION__PLANNING__ENABLED` | `true` or `false` | false | no | Builds the production planner ([ADR 0037](../adr/0037-production-planner.md)). Requires `INDUSTRY__ENABLED=true` and `COLONIES__ENABLED=true`; trips are read when logistics is on. No web route or command exists yet; off keeps migration `0030` applied and the eraser registered. |
| `EVE_COMPANION__PLANNING__SUGGESTIONS_ENABLED` | `true` or `false` | true | no | Writes pickup and shopping suggestions. `false` closes open suggestions and refuses to commit one; goals, receipts, plan links and exports keep working and committed suggestions are never changed. Independent of `PLANNING__ENABLED`. |
| `EVE_COMPANION__COLONIES__ENABLED` | `true` or `false` | false | no | Registers the `colonies` sync source (scope `esi-planets.manage_planets.v1`, read only), forecasts, extractor reminders and pickup records ([ADR 0035](../adr/0035-colonies-and-forecasts.md)). Requires `GRANTS__ENABLED=true`. Off stops sync and reminders; migration `0003` stays applied and the deletion hooks stay registered. |
| `EVE_COMPANION__COLONIES__REMINDERS_ENABLED` | `true` or `false` | true | no | Sends private extractor reminders (24 hours and 2 hours before expiry). `false` sends and changes nothing; confirmed pickups are never touched. |
| `EVE_COMPANION__COLONIES__SCHEMATICS_FILE` | file path | unset | no | JSON recipe data (format in ADR 0035). Unset: every factory recipe is unknown and nothing is forecast for factories. A file that cannot be read or is invalid stops start-up when colonies are enabled. |
| `EVE_COMPANION__COLONIES__STALE_AFTER_HOURS` | positive integer | 6 | no | Hours before a colony layout is flagged stale. |

## Compose overrides
`compose.yaml` loads the env file (`.env`, or the file named by `COMPANION_ENV_FILE`) and then sets three values itself, which therefore win over the file: `EVE_COMPANION__REDIS__URL` (the `redis` service), `EVE_COMPANION__DATABASE__URL` (built from `POSTGRES_PASSWORD`, user `eve_companion`, the `postgres` service and `COMPANION_DB_NAME`) and `EVE_COMPANION__APP__BIND_ADDR` (`0.0.0.0:8080` inside the container). Compose substitutes `POSTGRES_PASSWORD` and `COMPANION_DB_NAME` from `.env` or from `--env-file`; they are not read from `COMPANION_ENV_FILE`, so pass the same file with `--env-file` when you use another one. Variables that belong to Compose itself and are not application settings: `POSTGRES_PASSWORD` (required: use `openssl rand -hex 32`, since it is placed in a URL), `COMPANION_DB_NAME` (default `eve_companion`; set to a restored database to switch to it), `COMPANION_POSTGRES_VOLUME` (default `eve-companion-postgres`), `COMPANION_ENV_FILE` and `COMPANION_HOST_PORT` (default 8766, bound to `127.0.0.1`). The retired `EVE_COMPANION__DATABASE__PATH` is refused. See `docs/operations/deployment.md`.
