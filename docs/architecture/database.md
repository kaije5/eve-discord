# Database architecture

Authoritative source for the SQLite schema conventions, migrations and repositories.

Status: Phase 2 implemented for the platform tables; Phase 3 adds the accounts tables; Phase 4 adds the `market_data_*` tables; Phase 5 adds the demand holders and the `market_alerts_*` tables; P01 adds workspaces (migration 0011).

## Connection
`platform-storage` opens one SQLx pool (`DATABASE__MAX_CONNECTIONS`). Every connection uses WAL journaling, `synchronous=NORMAL`, `foreign_keys=ON` and a busy timeout (`DATABASE__BUSY_TIMEOUT_MS`). The file and its parent directory are created when missing. The file must live on local storage ([ADR 0004](../adr/0004-sqlite-source-of-truth.md)). Module storage adapters also use `sqlx` under [ADR 0018](../adr/0018-phase-3-adapters-and-ports.md).

## Conventions
- Timestamps are UTC unix milliseconds in `INTEGER` columns (`kernel::UnixMillis`).
- Discord and EVE ids are `u64` in code. They are stored as `INTEGER` through a checked conversion; a value above `i64::MAX` is an error, never wrapped.
- ISK is stored as integer hundredths (Phase 4).
- SQL is parameterized; `sqlx::query` is used at runtime, not the `query!` macros, so builds need no database.
- Transactions are short and never span a network call.

## Migrations
One shared history in `migrations/`, applied by `Database::migrate` (embedded with `sqlx::migrate!`). Applied files are never edited; changes are new files. Platform tables are unprefixed; module tables carry the module name (`accounts_*`, `market_data_*`, `market_alerts_*`). See [ADR 0017](../adr/0017-scheduling-in-sqlite-and-shared-migrations.md).

## Platform tables (migration 0001)
| Table | Purpose |
|---|---|
| `outbox` | Pending integration events: target queue and the job envelope, written in the producer's transaction. Statuses `pending`, `published`, `failed`. A unique index on `(queue, idempotency_key)` allows one row per key; a row that cannot be decoded is marked `failed` instead of blocking the batch. |
| `job_executions` | One row per job attempt. A partial unique index on `idempotency_key` where `status = 'succeeded'` allows at most one success per key. At start-up, rows still `running` after longer than the longest handler timeout plus the lease lifetime are closed as `failed` with category `Abandoned`; a redelivery of the same attempt reopens its row. |
| `scheduled_jobs` | Persisted recurring and one-shot schedules. The scheduler turns due rows into outbox rows in one transaction. A row that cannot be decoded is disabled and logged. |

## Accounts tables (migrations 0003 and 0011)
Migration `0011` ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)) rebuilt the 0003 tables around workspaces and gave every existing Discord user one workspace holding their characters.
| Table | Purpose |
|---|---|
| `accounts_workspaces` | The owner of a player's private data: `workspace_id` (32 lowercase hex characters, 128 random bits, checked by a `CHECK`), `kind` (`personal` only), `created_at`. Backfilled workspaces take the user row's creation time. |
| `accounts_users` | The optional Discord attachment of a workspace: `discord_user_id` (primary key), `workspace_id` (unique, so one Discord user per workspace), `consent_at` (first successful opt-in), `delivery_state` (`unknown`, `ok`, `needs_attention`) with `delivery_code` (`app_uninstalled`, `blocked`, `other`), `delivery_checked_at`, `last_test_at` (used to refuse repeated test messages). A Discord user's row and workspace are created together on first use inside one write transaction. |
| `accounts_characters` | Linked EVE characters. `character_id` is the primary key, so a character belongs to at most one workspace. A partial unique index allows one primary character per workspace. `owner_hash` holds the EVE SSO `owner` claim from the last login that proved control (`NULL` for links made before it was kept; a token without an owner never erases it). No OAuth token is stored ([ADR 0012](../adr/0012-oauth-credential-retention.md)). |

Unlinking deletes `accounts_characters` rows only; the workspace, user row, consent and delivery state stay. Account deletion removes the characters, the user row and the workspace. The SQL lives in the accounts module's `sqlite` adapter ([ADR 0018](../adr/0018-phase-3-adapters-and-ports.md)). `Database::migrate_to(version)` applies the history up to a version, for migration tests.

## Market data tables (Phase 4)
Migration `0004`: the SDE catalog. Only published types are stored.
| Table | Purpose |
|---|---|
| `market_data_sde_release` | Single row (`id = 1`): `release_id`, `fingerprint` (the per-table SDE `version` hashes joined; an import is skipped when it matches), `imported_at`. |
| `market_data_types` | `type_id`, `name`, `name_lower`, `market_group_id`, `marketable` (1 when a market group exists). Index on `(marketable, name_lower)`. |
| `market_data_regions` | `region_id`, `name`, `name_lower`. |
| `market_data_stations` | NPC stations: `station_id`, composed `name`, `name_lower`, `region_id`. |
The import replaces all four in one transaction. The SQL lives in the market-data module's `sqlite` adapter.

Migration `0005`: collection state, all keyed by `market_data_subscriptions.id`.
| Table | Purpose |
|---|---|
| `market_data_subscriptions` | One row per `region_id + type_id`; `demand` is the number of holders in `market_data_demand_holders` (migration 0006), recomputed with every holder change. Collection runs while demand is above zero. |
| `market_data_snapshots` | The latest complete order snapshot: `observed_at` (ESI `Last-Modified`), `fetched_at`, `etag`, `expires_at`, `order_count`. |
| `market_data_snapshot_locations` | Best sell and best buy (integer hundredths) and volumes per `location_id` for that snapshot. Region and NPC-station prices are derived from these rows. |
| `market_data_history` | Daily rows: `day` (days since epoch, UTC), `average`, `volume`, `order_count`. |
| `market_data_history_state` | `etag`, `expires_at`, `fetched_at` of the last history fetch. |
| `market_data_baselines` | Volume-weighted average per window (`window_days`), with `days_used` and `total_volume`. |

Migration `0006`: `market_data_demand_holders (holder, subscription_id, created_at)`, one row per named holder ([ADR 0021](../adr/0021-idempotent-market-demand-holders.md)). It also resets `demand` to 0, since no production caller had raised it.

## Market alerts tables (migrations 0007 and 0008)
| Table | Purpose |
|---|---|
| `market_alerts_alerts` | One row per alert: owner, `region_id`, `type_id`, `scope` with `location_id`, `side`, `kind` (`price` with `price_threshold` in hundredths, or `average` with `percent_threshold` as an exact decimal string and `window_days`), `direction`, `repeat`, `cooldown_ms`, `hysteresis`, `status` (`active`, `paused`, `completed`, `deleted`), `phase` (`unknown`, `armed`, `met`, `waiting`), `version` (compare-and-set), `last_observed_at`, `last_evaluated_at`, `last_trigger_at`, `demand_key` (unique; its demand holder). `CHECK` constraints tie scope to location and kind to its threshold columns. Partial index on `(region_id, type_id)` for active alerts, index on `(owner_id, status)`. |
| `market_alerts_events` | One row per crossing: unique `event_key`, `alert_id`, `owner_id`, `outcome` (`triggered`, `cooldown`), `price`, `baseline`, `deviation`, `observed_at`, `delivery` (`pending`, `suppressed_cooldown`, `suppressed_no_consent`, `suppressed_blocked`). Deleting an alert is a status change, so its events stay until retention (Phase 7). |
| `market_alerts_notifications` | One row per eligible event, deleted with its event. Tracks current state, send count, safe error category, update time, retry deadline and whether the pause button is still valid. See [notification delivery](notification-delivery.md). |

Migration `0009` adds `job_executions.retry_at` (when a retried attempt is due), used to keep retry deadlines when jobs are republished after a Redis loss.

Migration `0015` adds three nullable columns to `market_alerts_alerts` (`covered_observed_at`, `covered_baseline_revision`, `covered_inputs_valid`): durable proof of the inputs the evaluator last handled, read by [monitoring](../operations/observability.md#evidence-providers-phase-9-job-92). Existing rows keep their real `last_observed_at` as proof; no baseline revision is invented for them.

Migration `0016` adds `ix_market_alerts_events_created` on `market_alerts_events (created_at)`, so monitoring reads the trailing 24 hours of events without scanning the table.

Migration `0010` indexes execution history by idempotency key, status and descending attempt for recovery and retention. Its delete trigger transfers successful keys to `job_completion_guards` atomically. See [ADR 0024](../adr/0024-durable-completion-guards.md).

## Inventory tables (migrations 0018 and 0019)
[ADR 0030](../adr/0030-inventory-and-reservations.md). `market_data_types.volume_micro_m3` (migration 0018) holds the SDE volume in integer micro cubic metres, `NULL` when unknown; the same migration clears `market_data_sde_release` so the next start re-imports the types. Migration 0019 adds six tables, all keyed by `workspace_id`. Each references `accounts_workspaces (workspace_id) ON DELETE CASCADE`, the only foreign key into another module's tables: it makes a write that races with account deletion fail in its own transaction and removes the rows with the workspace. (Migration 0019 was edited before it was merged or applied anywhere.) `inventory_snapshots` holds one row per committed asset sync of a character and keeps the current and the previous one; `inventory_groups` holds the aggregates of a snapshot (one row per root location, root kind and type, with `eligible`, `assembled`, `fitted`, `hold`, `non_transferable` and `unresolved` counts) and is deleted with its snapshot; item rows are never stored. `inventory_manual_stock` has one row per workspace, location and type with a `version` for guarded writes, the author and the update time. `inventory_aliases` holds private location names, `inventory_floors` the quantity kept back per type, and `inventory_reservations` the holds, with a unique `(workspace_id, idempotency_key)` and a request digest to tell a replay from a different request. Consumed and released reservations are not pruned in P03.

## Depth and contracts tables (migrations 0020 and 0021)
[ADR 0031](../adr/0031-contracts-and-obligations.md). Migration 0020 adds `market_data_snapshots.levels_stored` and `market_data_snapshot_locations.asks_truncated` and `bids_truncated`, and the table `market_data_snapshot_levels` (at most ten price levels per side per location of a snapshot, cascading with it); a snapshot with `levels_stored = 0` predates depth and answers "not collected". Migration 0021 adds `contracts_obligations` (one row per imported contract or manual entry, with the character's `isk_in`, `isk_out` and `collateral` in hundredths, `volume_micro_m3`, `deadline_at`, `items_state`, `evidence_conflict`, `vanished` and a `version`), `contracts_items`, `contracts_evidence` (acceptance and completion, first sighting wins), `contracts_reviews` (the version the player acknowledged), `contracts_reminders` (unique per obligation, deadline and threshold) and `contracts_sources` (the last complete import of a character). Every `contracts_` table that carries a workspace references `accounts_workspaces (workspace_id) ON DELETE CASCADE`.


## Logistics tables (migrations 0022 and 0023)
[ADR 0032](../adr/0032-trips-and-custody.md). Logistics tables are all scoped by `workspace_id`, which references `accounts_workspaces (workspace_id) ON DELETE CASCADE` (the workspace is the platform's ownership root, [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)). `logistics_trips` holds the header, a `version` for guarded writes, `cancelled_at`, the manually reported exit (label, kind, report time) and the route notes of each leg. `logistics_holds` and `logistics_hold_types` hold a hold's capacity in integer micro cubic metres and, for a specialised hold, the item types it accepts. `logistics_lines` holds one manifest line: leg, hold, type, quantity, the unit volume it was accepted at, the stock group it draws from, the reservation id and its `revision`, the totals `collected`, `delivered`, `returned` and `lost` (CHECK constraints keep `delivered + returned + lost <= collected <= quantity`), a `requirement_ref` and an optional value limit in integer ISK hundredths. `logistics_events` is the custody history, with a UNIQUE key on line, kind and resulting total so one step is written once. No table stores a phase: it is derived from the line totals. Times are UTC milliseconds from the injected clock. Trips are not pruned. The workspace limit applies to open trips, including cancelled trips with unresolved custody. `logistics_pending_releases` stores reservation IDs that inventory still needs to release. Cancellation, line removal and failed allocation record these requests in the same transaction that detaches or retires the reservation. Logistics retries them at startup and during stock changes.

## Monitoring tables (migration 0017)
`monitoring_state`, `monitoring_buckets`, `monitoring_bucket_series` and `monitoring_incidents` hold work-verification history ([observability](../operations/observability.md#sampling-history-and-incidents-phase-9-job-94)). Aggregates only: statuses, fixed reason codes and counts, UTC millisecond timestamps, 15-minute buckets. They carry no user, workspace, character or alert reference. One open incident per component and reason is enforced by a partial unique index. Buckets and resolved incidents are pruned after seven days by `RunRetention`.
