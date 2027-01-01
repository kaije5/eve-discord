# Data retention

Authoritative source for retention periods, user data deletion and account unlinking.

Status: unlink behavior implemented (Phase 3). Automated retention implemented in Phase 7 step 3. Account deletion implemented in Phase 8 ([ADR 0025](../adr/0025-account-deletion-across-modules.md)).

## Unlinking
`/eve-logout` asks for confirmation, then removes every character link of the Discord user. It keeps the account row, consent and delivery state, so a later login does not repeat the opt-in and alerts are not lost. Nothing else is deleted by it. The operation is idempotent. No credential exists to revoke because none is retained.

## EVE credentials
The grants module keeps one encrypted refresh token per granted character. Access tokens are held in memory only and are never written. The credential is deleted, in one transaction with the grant, its feature rows, its sync rows and its schedules, when:
- the user disconnects the grant,
- the character is removed from the workspace (including logout and a character moving to another workspace),
- the account or workspace is deleted,
- a refresh shows the token now belongs to another character or account, or
- EVE rejects the token and the grant is removed by the user.

After the delete the module asks EVE to revoke the token (best effort) and purges the data each feature source holds for that character. The delete and a row in `grants_pending_purges` are written in one transaction, and the row is cleared only after every source has purged. A failed purge is logged (the Go backend has no `grants_purge_total` counter yet; that is open item F4 in `docs/development/g08-retirement.md`), and the owed purge is retried by the hourly `grants-rotate-keys` job, by the next removal of that character and by workspace erasure. A new consent for the same character replaces the owed purge of the features it enables, because its first sync replaces that data; features it does not enable stay owed. Before purging an owed row, the sweep leaves out features a live grant covers again. Row numbers come from a counter (`grants_purge_seq`, migration 0014) that never goes back, so an old attempt cannot clear a newer row. A per-character lock (`purge::lock_character`) serializes the purge of an owed row, a sync commit and a consent write, so a sweep that read a row earlier cannot erase data a reconnect has just synced. The lock is held in one process, which matches the single-instance deployment. A disconnect whose database delete fails reports the failure; only the revoke and the purge are best effort. Character removal is likewise recorded in `accounts_pending_removals` in the same transaction as the unlink, and cleared after every removal listener has run (with grants off no listener exists, so the rows wait until grants are on); the next sign-in, logout or start-up retries it. `/eve-logout` and a sign-in that moves a character therefore unlink first and run the listeners after, and a failing listener no longer blocks the unlink or the sign-in. A consent that finishes after its character was unlinked removes the grant it just stored. An owner change found during a refresh deletes the grant and purges its data like any other removal. At start, when grants are enabled, the process checks that it holds the key of every sealed credential and refuses to start otherwise, naming only the key id. A grant that EVE no longer honors is marked as needing reconnection and stops syncing, and its ciphertext is kept until the user reconnects or disconnects.

In Go (G06.7B) the same guarantees hold without the in-process lock, so they also hold across processes: the sweep (`grants.rotate_keys`, hourly, and once at start, with grants on or off) takes the workspace lock that every consent, disconnect and workspace erasure takes, reads what is owed now, leaves out the features a grant covers, runs the purgers and clears the row in one transaction. A consent therefore either commits before the sweep (and settles the owed features it enables, so the sweep finds nothing to erase) or waits until the purge is done and syncs afterwards. A consent that drops features the grant it replaces had owes a purge for them. A sync that commits after its grant was removed purges again, and when that purge fails the feature is owed again, so the late write cannot outlive the sweep. Every purger is tried for a row, a row is cleared only when all succeeded, and a failure message names the purger, never the data.

## Inventory
[ADR 0030](../adr/0030-inventory-and-reservations.md). Only aggregates of a character's assets are stored: counts per place and type, never item rows. At most two snapshots per character are kept (current and previous). Disconnecting the asset grant deletes that character's snapshots; removing the character from the workspace deletes its snapshots and its reservations; deleting the account or workspace deletes every inventory row of the workspace (the eraser, and a cascade from the workspace row). The hooks are registered even when inventory is switched off, so stock saved earlier is still removed. A stock write that races with deletion is refused. Manual stock, place names and floors belong to the workspace and survive a disconnect. Consumed and released reservations are kept until the workspace is deleted (no pruning in P03; a known limitation).

## Contracts and obligations
[ADR 0031](../adr/0031-contracts-and-obligations.md). Imported obligations (terms, item lines of an exchange, acceptance and completion evidence) stay while the grant is active and the contract is in ESI's list. A closed or finished one is dropped 60 days after ESI last listed it; an open one is never dropped by age and is flagged instead. A courier's cargo is never read or stored, only its volume. Disconnecting the contracts grant or removing the character deletes that character's imported obligations and its import record; manual entries stay until the player removes them or the workspace is deleted. Reminder rows follow their obligation. Market depth levels belong to market snapshots and follow the snapshot retention.

## Finance
[ADR 0036](../adr/0036-finance.md). Purchases, sales and transfers entered by the player stay until the player removes them or the workspace is deleted. With the wallet permission granted, the journal rows that matter to a sale (`market_transaction`, `transaction_tax`, `brokers_fee`), the market transactions and an import record are stored per character; other journal rows are counted and dropped. Disconnecting the wallet grant or removing the character deletes that character's imported rows; a manual record the wallet had taken over becomes manual again. Deleting the account or workspace deletes every finance row, with the module on or off. There is no age pruning in P09: ESI shows about thirty days, rows already stored stay. The wallet balance and the other journal rows are never stored.

## Planning
[ADR 0037](../adr/0037-production-planner.md). Goals, their input lines, suggestions, receipts and export records belong to a workspace and are kept until the player cancels or the workspace is deleted; cancelling closes open suggestions and keeps committed ones and receipts as history. Receipts store only an external record id (a pickup id or a trip line id) and a quantity. Nothing is logged or used as a metric label. Deleting the workspace removes every planning row, with the module on or off. There is no age pruning in P08. The profit finder (L04, ADR 0047) also keeps, per workspace, its settings, a watchlist of at most 50 products, at most 500 hidden blueprints, at most 500 dismissals and at most 150 last-seen figure rows; these are the pilot's own choices and view history, no price is kept to rank with, and they go with the workspace; deleting it also releases the finder's market holder (`planning:profit:{workspace}`) before its rows go, so no market stays collected for nobody.

## Trips
[ADR 0032](../adr/0032-trips-and-custody.md). Trips, holds, lines and the custody history belong to a workspace and are kept until the workspace is deleted. No cargo, route or exit text is logged or used as a metric label. Removing a character deletes that character's uncollected outbound lines (their reservations go with the character); goods already collected stay in the trip as custody. Custody events are not pruned. Redis holds nothing for trips.

## Short-lived data
Login state and PKCE verifier live in Redis for at most `SECURITY__OAUTH_STATE_TTL_SECS` and are removed on first use.

## Automated retention
A `RunRetention` job (Maintenance queue, one at a time, 5 min timeout) runs every ten minutes from a persisted schedule (`retention`), up to 20 rounds of 500 rows per kind. A run that stops at 20 rounds logs `more = true` and the next scheduled run continues. Six runs allow up to 60,000 finished jobs per hour, leaving room for evaluation and delivery above the roughly 12,000 hourly orders jobs at 1,000 markets. Monitor repeated saturation and backlog growth. All deletes are short `BEGIN IMMEDIATE` transactions; all cutoffs are UTC and exclusive (a row exactly at the cutoff is kept). The job logs only counts.

**Go backend (G06.7C).** `backend/internal/platform/retention` is the same job with the same settings, rounds, batches, cutoffs and tables as above, plus the seven-day `monitoring_*` pruning of the [monitoring history](../operations/observability.md). The platform owns the job and the job-record and monitoring statements; market data and market alerts each own their prune call; the job sees them only through interfaces it defines, and `internal/app` wires them. A run whose context ends (shutdown, timeout) stops between rounds and ends without an error; an error from a store is a transient infrastructure failure the engine retries. Every statement is bounded by the batch and selects `FOR UPDATE SKIP LOCKED`, so two runs or a run beside recovery remove each row once and never wait. Removing a succeeded execution writes its completion guard in the same transaction (the `preserve_job_success` trigger), and guards are never pruned, so a late redelivery of a removed success is still refused. `EnsureSchedule` inserts the schedule only when it is absent and otherwise only restores its interval, so a restart or a switch-over keeps the stored next run (the reference resets it to now at every start).

| Data | Setting (default) | Removed when | Never removed |
|---|---|---|---|
| Order snapshots and their location rows | `DATABASE__SNAPSHOT_RETENTION_DAYS` (30) | The market has no demand and the snapshot was fetched before the cutoff | Snapshots of markets some alert still wants. The table holds one snapshot per market; a removed one is fetched again by the next collection, without a conditional request |
| Daily history | `DATABASE__HISTORY_RETENTION_DAYS` (365) | Its UTC day is before `today - max(setting, longest supported baseline window)` | Days inside a configured baseline window, whatever the setting. Stored baselines and history validators are untouched |
| Finished jobs: outbox rows and execution records | `DATABASE__JOB_RETENTION_DAYS` (14) | The outbox row was published before the cutoff and its job is final (`succeeded`, `dead_lettered`, or `failed` for a reason other than a dead worker). Its execution rows go in the same transaction. Final execution rows without an outbox row (scheduled jobs) go when finished before the cutoff | Pending rows, unpublished rows, jobs running, waiting for a retry or abandoned by a dead worker, however old |
| Alert crossings and their notification records | `DATABASE__EVENT_RETENTION_DAYS` (90) | Created before the cutoff and delivery is over (`sent`, `failed`, `cancelled`, suppressed) | `pending`, `sending` and `blocking` deliveries; crossings still waiting for a notification record; the newest crossing of an alert that still exists |
| Deleted alerts | `DATABASE__EVENT_RETENTION_DAYS` | Soft-deleted before the cutoff and no crossing remains | Alerts that are not deleted |
| Users, consent, linked characters, active alert configuration, market catalog | none | Never automatically; explicit user action only | |
| Login state, leases | TTLs | Expire in Redis | |

Redis stream messages can survive indefinitely before acknowledgement. When the database deletes a successful execution, it retains the idempotency key indefinitely in `job_completion_guards` in the same transaction. The supervisor checks both stores before running a handler. See [ADR 0024](../adr/0024-durable-completion-guards.md).

## Account deletion
`/eve-delete-account` asks for confirmation with buttons only the caller can press. On confirmation it removes, for the caller only:

| Module | Removed |
|---|---|
| `market-alerts` | Every alert (any status), its crossings and their notification records. The alerts' market-demand holders are released, so a market nobody else wants stops being collected |
| `grants` | Every EVE grant of the workspace: ciphertext, features, sync state and schedules, then the data of each feature source |
| `inventory` | Asset snapshots and their groups, manual stock, place names, floors and reservations of the workspace |
| `planning` | Goals, input lines, suggestions, receipts and export records of the workspace |
| `finance` | Purchases, sales, transfers, imported wallet journal rows and import records of the workspace |
| `contracts` | Imported and manual obligations, their items, evidence, reviews, reminders and import records of the workspace. The markets the obligations held for appraisal are released |
| `logistics` | Every trip of the workspace with its holds, lines and custody history |
| `accounts` | Linked characters and the user row with consent and delivery state |

Order ([ADR 0025](../adr/0025-account-deletion-across-modules.md)): the alerts are first marked deleted (an evaluation already running loses its write), the holders released, the alert rows deleted; then the account rows in one transaction; then the alert step again, for anything created meanwhile. Every step is idempotent. If one fails the user sees "run the command again". A failure in the first pass leaves the account row in place. A failure in the final pass happens after the account rows are gone, and running the command again finishes the alert data.

Not removed, by design:
- Shared market data (orders, history, catalog). It is keyed by market, not by person.
- A Discord message already handed to Discord, including one in flight while the deletion runs; that job ends without saving a result. A delivery job that starts after the deletion finds no row and sends nothing.
- Job records (`outbox`, `job_executions`, `job_completion_guards`). They hold ids and idempotency keys, not names or settings, and expire under the job retention above (guards stay, see ADR 0024).
- Application logs. They carry no Discord ids at `info` level for this command; the operator's log retention applies.
- Backups. They keep the data until they expire on the schedule in [backup and restore](../operations/backup-restore.md); restoring an older backup restores the user. No tool rewrites backups.

Operator fallback when the command cannot be used (for example the user removed the app): verify the request comes from that Discord account, take a backup, then run the same deletion by hand in PostgreSQL (`docker compose exec postgres psql -U eve_companion`, inside one transaction) for the user's id `U`: delete `market_alerts_notifications` rows of `U`'s events, `market_alerts_events` and `market_alerts_alerts` where `owner_id = U`, `accounts_characters` and `accounts_users` where `discord_user_id = U`. Restart the application; the start-up reconcile removes the orphaned demand holders.

## Monitoring history
Work-verification history (`monitoring_*` tables, migration 0017) is aggregate: statuses, fixed reason codes and counts. It holds no user, workspace, character, alert or message data and no raw error text, so `/eve-delete-account` has nothing to erase there and does not touch it; later samples simply count fewer alerts. Buckets (15 minutes) and resolved incidents are removed after seven days by the `RunRetention` job, in batches, with an exclusive UTC cutoff. The Go build keeps the same tables and removes old monitoring history in its `RunRetention` job (G06.7C). Open incidents are kept until they resolve. Backups contain the same aggregates and expire with the backup.
