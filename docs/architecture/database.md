# Database architecture

> **Rust-era implementation details.** Since G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)) the backend is Go. Names such as `platform-storage`, `Database`, `sqlx` and `StorageError` below describe the retired Rust code (tag `rust-l02-final`); the Go equivalents are `backend/internal/platform/pg`, `migrate` and `pgtest`, and every SQL statement is declared through `pg.Static` or `pg.NewFamily` ([testing](../development/testing.md#sql-checks-go)). The conventions (UTC timestamps, integer-hundredths ISK, module table prefixes, `SKIP LOCKED` leases, short transactions, the one migration history) still hold. SQLite is gone.

Authoritative source for the schema conventions, migrations and repositories. The runtime store is PostgreSQL ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md)); the SQLite sections below describe the legacy schema that the PostgreSQL baseline reproduces. Type mapping is in [PostgreSQL schema](postgres-schema.md).

Status: Phase 2 implemented for the platform tables; Phase 3 adds the accounts tables; Phase 4 adds the `market_data_*` tables; Phase 5 adds the demand holders and the `market_alerts_*` tables; P01 adds workspaces (migration 0011).

## Connection and runtime storage contract
`platform-storage` opens one SQLx PostgreSQL pool from `DATABASE__URL` (a secret; see [configuration](../operations/configuration.md)). Only this crate builds the pool; module adapters receive a `Database` and use `db.pool()`, `db.begin()` and the `Connection` and `Tx` aliases.

- **Startup.** `Database::connect` returns after one connection works. Errors are fixed phrases ("database authentication failed", "database not found", "database connection failed or timed out"); they never contain the URL, host, user, database name or password. `application_name` is `eve-companion`.
- **Bounded waiting.** `DATABASE__ACQUIRE_TIMEOUT_MS` limits the wait for a pooled connection. The server enforces `statement_timeout`, `lock_timeout` and `idle_in_transaction_session_timeout` (`DATABASE__STATEMENT_TIMEOUT_MS`, `__LOCK_TIMEOUT_MS`, `__IDLE_IN_TRANSACTION_TIMEOUT_MS`) as session settings, so a runaway statement or a stuck holder cannot pin locks or connections.
- **Migrations.** `Database::migrate` applies `migrations/postgres/` (SQLx history version 1 is the baseline of SQLite 1 to 23). `Database::ping`, used by `/readyz`, compares `_sqlx_migrations` with the embedded history: an unknown (newer), failed, altered or missing migration is not ready. Two processes that migrate at once are serialized by SQLx.
- **Transactions.** `db.begin()` is `READ COMMITTED`. `db.begin_serializable()` is `SERIALIZABLE`. Rules for read-modify-write code (ADR 0033): lock the stable parent row first (`SELECT ... FOR UPDATE`), also when a dependent row does not exist yet; take locks in one order; prefer conditional updates and `ON CONFLICT` with the unique idempotency keys; keep the outbox write in the same transaction; never hold a transaction across a network call.
- **Retry.** A lost serialization race, a deadlock victim and a lock timeout surface as `StorageError::Retryable(reason)`. `platform_storage::retry_transaction(&db, attempts, || async { ... })` runs the whole transaction again, without sleeping, up to `attempts` runs. The closure must begin and commit its own transaction and must have no effect outside the database. Never wrap a Discord or ESI call in it.
- **Queues.** `outbox::claim_batch*` leases rows (`FOR UPDATE SKIP LOCKED`, `available_at` moved forward by `outbox::CLAIM_LEASE`), so concurrent dispatchers receive disjoint rows and a dead claimant's rows return when the lease ends. `mark_published` drops the lease. `outbox::release` hands a claimed row back. `schedule::get_enabled` locks the schedule row, so a second scheduler that planned the same due time skips it. Retention and recovery statements use `SKIP LOCKED` and never wait on each other.
- **Observability.** `Database::render_metrics` adds `db_pool_connections{state}`, `db_pool_max_connections`, `db_acquire_duration_seconds`, `db_transaction_rollbacks_total{cause}`, `db_transaction_retries_total`, `db_lock_waiting_sessions` and `db_deadlocks_total` to `/metrics`. The last two come from the server (`pg_stat_activity`, `pg_stat_database`).
- **No SQLite.** Nothing in the workspace opens SQLite any more: the backup commands and the transfer tool were removed on 2026-12-21 after the cutover. `Database::migrate_to` no longer exists: the PostgreSQL history has one version.

## Conventions
- Timestamps are UTC unix milliseconds in `BIGINT` columns (`kernel::UnixMillis`).
- Discord and EVE ids are `u64` in code. They are stored as `BIGINT` through a checked conversion; a value above `i64::MAX` is an error, never wrapped.
- ISK is stored as integer hundredths (Phase 4).
- SQL is parameterized with `$1`, `$2`. The platform repositories use `sqlx::query` at runtime for now; compile-time checking of literal queries arrives with the offline metadata set (assignment 6). Dynamic SQL needs `sqlx::AssertSqlSafe` and an integration test.
- Text order: PostgreSQL follows the database collation. Where the order of text keys matters, write `COLLATE "C"` (bytewise, as SQLite did).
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

Unlinking deletes `accounts_characters` rows only; the workspace, user row, consent and delivery state stay. Account deletion removes the characters, the user row and the workspace. The SQL lives in the accounts module's `sqlite` adapter ([ADR 0018](../adr/0018-phase-3-adapters-and-ports.md)).

## Market data tables (Phase 4)
Migration `0004`: the SDE catalog. Only published types are stored.
| Table | Purpose |
|---|---|
| `market_data_sde_release` | Single row (`id = 1`): `release_id`, `fingerprint` (the per-table SDE `version` hashes joined; an import is skipped when it matches), `imported_at`. |
| `market_data_types` | `type_id`, `name`, `name_lower`, `market_group_id`, `marketable` (1 when a market group exists), `volume_micro_m3` and `category_id` (SDE category, `NULL` when unknown; PostgreSQL migration 0002). Index on `(marketable, name_lower)`. |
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

## Colonies tables (migration 0003, PostgreSQL history)
[ADR 0035](../adr/0035-colonies-and-forecasts.md). `colonies_layouts`, `colonies_pins`, `colonies_pin_contents`, `colonies_routes` and `colonies_observations` hold the last complete read of a character's colonies, replaced whole in one transaction. A pin whose `contents_observed` is 0 was reported without contents: unobserved, not empty. `colonies_reminders` is unique per workspace, character, planet, pin, expiry and lead, so a replayed sync creates nothing and a restarted extractor (new expiry) closes the old rows unsent. `colonies_pickups` holds proposals and confirmed movements with a per-workspace unique confirmation key; it has no foreign key to layouts, so replacing or purging a layout never loses a confirmed pickup. Every table references `accounts_workspaces (workspace_id) ON DELETE CASCADE`.

## Monitoring tables (migration 0017)
`monitoring_state`, `monitoring_buckets`, `monitoring_bucket_series` and `monitoring_incidents` hold work-verification history ([observability](../operations/observability.md#sampling-history-and-incidents-phase-9-job-94)). Aggregates only: statuses, fixed reason codes and counts, UTC millisecond timestamps, 15-minute buckets. They carry no user, workspace, character or alert reference. One open incident per component and reason is enforced by a partial unique index. Buckets and resolved incidents are pruned after seven days by `RunRetention`.

## Finance tables (migration 0020)
[ADR 0036](../adr/0036-finance.md). `finance_lots` (purchases) and `finance_sales` hold one row per record, manual or imported. A wallet row has a `character_id` and a `source_ref` (the transaction id), enforced by a CHECK, and is unique per `(workspace_id, character_id, source_ref)`; `adopted = 1` marks a manual record a wallet row took over. `unit_cost` is NULL when the cost is unknown; a sale's `fees_manual` is the player's own figure with its author and time, kept beside journal data. `finance_journal` keeps only the `market_transaction`, `transaction_tax` and `brokers_fee` rows, unique per `(workspace_id, character_id, journal_id)`. `finance_transfers` records ISK or goods moved between the player's own characters and is never an input to a result. `finance_sources` is the last complete wallet import per character. Every table references `accounts_workspaces (workspace_id) ON DELETE CASCADE`. Imports and edits lock the workspace row (`FOR NO KEY UPDATE`) in their transaction, so a sync that finishes after account deletion fails instead of recreating data. Cost basis is never stored; it is recomputed on read.

## Planning tables (migration 0030)
[ADR 0037](../adr/0037-production-planner.md). `planning_goals` holds one row per build goal (product, units, stock source and location, state, optional industry plan id, `consumed_at`, `delivered_output`, a version for guarded writes). `planning_lines` holds its inputs: a stable `line_no`, a `revision` that rises when quantity or policy changes, and `active = 0` for a retired line; one live line per type is enforced by a partial unique index. `planning_suggestions` is unique per `(goal_id, line_no, line_revision, kind)`, so a replayed refresh cannot add a second pickup or shopping line. `planning_receipts` is unique per `(workspace_id, source_kind, source_id)`: one pickup or trip line is attributed to one requirement, ever. `planning_exports` records exports of delivered surplus with an idempotency key per goal. Nothing here is stock or a reservation. Every table references `accounts_workspaces (workspace_id) ON DELETE CASCADE`. Writes lock the workspace row (`FOR NO KEY UPDATE`) and then the goal row. Migration 0031 adds `planning_suggestions.received_baseline`. Migrations 0032 to 0036 add the build planner's tables ([ADR 0046](../adr/0046-build-tree-on-the-planning-module.md)): `planning_trees` (root type, units, build location, state, version), `planning_tree_goals` (one goal per node set to build; a goal is in at most one tree, a node is built once per tree, and the creation order is unique), `planning_tree_picks` (one override per node with the free units it was made against), `planning_tree_settings` (one row per workspace: 1 to 8 hubs, a valuation hub that is one of them, an optional hauling rate in hundredths of ISK per m³ and, from 0036, the optional name of the industry facility profile the workspace's trees are built in, checked by the use case against the workspace's own profiles and not by a foreign key) and, on `planning_lines`, the policy `build` and a `build_goal` that a line has exactly when its policy is `build`. All four tables reference `accounts_workspaces` with `ON DELETE CASCADE`; the eraser removes trees and settings before goals. They are numbered below 0050, which databases already hold; the runner applies them in any order and a test proves it. `ApplyTree` writes a tree, its goals and its tree-goal rows in one transaction (L03 T6): the workspace row, then the tree row, then each goal are locked; a tree is refused beyond 10 active trees or 200 active goals. The goal snapshot orders by `created_at`, then the goal's place in its tree, then the id, so a tree's goals are claimed leaves first. A dropped goal leaves `planning_tree_goals`; a cancelled tree keeps its rows. The recipe-cycle check runs under that lock, an industry plan backs one goal at a time, and a refresh that writes anything advances the goal's version, so a refresh computed from older state answers `Conflict` and is skipped.

### Planning: profit finder tables (migration 0038)
[ADR 0047](../adr/0047-profit-finder.md). Migration 0038 adds five tables, all referencing `accounts_workspaces (workspace_id) ON DELETE CASCADE`. `planning_profit_settings` is one row per workspace, created by the first save; a workspace with no row reads the defaults (profit per hour, instant sale, 10 runs, no hub) at version 0. It holds the objective, the price basis, 1 to 1,000 batch runs, up to 3 sale hubs with a valuation hub that is one of them (both empty together), an optional build place (source kind, character, location; all or none), an optional facility profile name (1 to 80 characters, no foreign key: the profile belongs to industry), an optional minimum margin in basis points, an optional exposure cap in hundredths of ISK, and a `version`. A save names the version it read: the store locks the workspace row, compares, and answers `ErrConflict` on a mismatch, so two saves from one version are decided one after the other. `planning_profit_watch` (watchlist: product, assumed ME 0 to 10, assumed TE 0 to 20 in steps of 2, added time; primary key workspace and product), `planning_profit_hidden` (hidden blueprint types), `planning_profit_dismissals` (product, structure fingerprint of 1 to 200 characters, the objective's figure in signed hundredths or NULL, time) and `planning_profit_seen` (product, invested, gross, fees, profit and profit per hour in signed hundredths or NULL, the observation time and the time seen) are sets per workspace. The counts are limits of the store, checked under the workspace lock so concurrent adds cannot pass them: 50 watchlist items, 500 hidden blueprints, 500 dismissals (`ErrProfitLimit`, code `profit_limit` on the wire); a new seen row beyond 150 replaces the row seen longest ago instead of failing, because the pilot can do nothing about it. Adding a member already in a full set changes it and is allowed. Removing a member that is not there is not an error. No price is stored for ranking: the last-seen figures exist only to show what changed, and nothing reads them to compute a list. The eraser removes all five tables; the workspace cascade removes them when the workspace row goes. Migration 0038 is numbered below 0050, which databases already hold; a test applies it on a history that ends at 0050. Migration 0039 adds the nullable `planning_profit_settings.fee_character_id` (a character id above zero, no foreign key: characters belong to another module): the character whose skills price a watchlist row the pilot does not own, null for the default ([ADR 0047, amendment T11](../adr/0047-profit-finder.md#amendment-t11-a-watchlist-row-borrows-a-characters-skills)). A test applies it alone on a history that ends at 0050 and keeps an existing settings row.

## Concurrency rules of accounts, grants and contracts (PostgreSQL)

SQLite's single write lock made every transaction of these modules exclusive. PostgreSQL does not,
so each read-modify-write names what it locks. The lock order is: user, then character, then
workspace row, then the grant row, then the purge counter.

- **Accounts.** A transaction-scoped advisory lock per Discord user (`accounts:user:<id>`) covers the
  first use that creates the user and workspace rows, where no row exists to lock; one per EVE
  character (`accounts:character:<id>`) covers a first link or a sale. The workspace row is locked
  `FOR NO KEY UPDATE` before the primary character is chosen and before a character moves; erasing
  an account takes it `FOR UPDATE`, so a writer that waited finds the workspace gone and starts over.
  `link_character`, `web_sign_in`, `unlink_all` and `delete_user` run through `retry_transaction`:
  two sales that move characters between the same two workspaces in opposite directions can deadlock,
  and the loser reruns. `AccountsStoreError::Contended` is that outcome after the attempts ran out.
- **Grants.** The grant row is locked `FOR UPDATE` before a disconnect reads it, and
  `upsert_connected` locks the existing row before it touches the purge counter, so a disconnect and a
  reconnect cannot deadlock. `record_sync` locks the grant row `FOR SHARE` at the expected generation: a
  disconnect or reconnect waits for the write, and a write that lost the race answers `false` instead of
  failing on the foreign key.
- **Contracts.** Syncs, manual adds, purges and erasure lock the workspace row `FOR NO KEY UPDATE`, so a
  duplicate sync of one character finds the first one's rows, the manual-entry limit holds, and a
  workspace erased meanwhile answers `NotFound`. `acknowledge` locks the obligation row. A reminder
  runner claims rows with `FOR UPDATE SKIP LOCKED` and leases them for ten minutes. While a reminder is
  `pending`, `contracts_reminders.resolved_at` holds the lease end (it is empty otherwise until the
  reminder closes); no schema change was needed. A transient failure releases the claim at once.

Sequences and ids: a workspace id is a version 4 UUID (122 random bits, not a credential), reminder ids
likewise.

