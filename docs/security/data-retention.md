# Data retention

Authoritative source for retention periods, user data deletion and account unlinking.

Status: unlink behavior implemented (Phase 3). Automated retention implemented in Phase 7 step 3. Full account deletion is **not implemented**: see [Account deletion](#account-deletion-not-implemented).

## Unlinking
`/eve-logout` asks for confirmation, then removes every character link of the Discord user. It keeps the account row, consent and delivery state, so a later login does not repeat the opt-in and alerts are not lost. Nothing else is deleted by it. The operation is idempotent. No credential exists to revoke because none is retained.

## Short-lived data
Login state and PKCE verifier live in Redis for at most `SECURITY__OAUTH_STATE_TTL_SECS` and are removed on first use.

## Automated retention
A `RunRetention` job (Maintenance queue, one at a time, 5 min timeout) runs every ten minutes from a persisted schedule (`retention`), up to 20 rounds of 500 rows per kind. A run that stops at 20 rounds logs `more = true` and the next scheduled run continues. Six runs allow up to 60,000 finished jobs per hour, leaving room for evaluation and delivery above the roughly 12,000 hourly orders jobs at 1,000 markets. Monitor repeated saturation and backlog growth. All deletes are short `BEGIN IMMEDIATE` transactions; all cutoffs are UTC and exclusive (a row exactly at the cutoff is kept). The job logs only counts.

| Data | Setting (default) | Removed when | Never removed |
|---|---|---|---|
| Order snapshots and their location rows | `DATABASE__SNAPSHOT_RETENTION_DAYS` (30) | The market has no demand and the snapshot was fetched before the cutoff | Snapshots of markets some alert still wants. The table holds one snapshot per market; a removed one is fetched again by the next collection, without a conditional request |
| Daily history | `DATABASE__HISTORY_RETENTION_DAYS` (365) | Its UTC day is before `today - max(setting, longest supported baseline window)` | Days inside a configured baseline window, whatever the setting. Stored baselines and history validators are untouched |
| Finished jobs: outbox rows and execution records | `DATABASE__JOB_RETENTION_DAYS` (14) | The outbox row was published before the cutoff and its job is final (`succeeded`, `dead_lettered`, or `failed` for a reason other than a dead worker). Its execution rows go in the same transaction. Final execution rows without an outbox row (scheduled jobs) go when finished before the cutoff | Pending rows, unpublished rows, jobs running, waiting for a retry or abandoned by a dead worker, however old |
| Alert crossings and their notification records | `DATABASE__EVENT_RETENTION_DAYS` (90) | Created before the cutoff and delivery is over (`sent`, `failed`, `cancelled`, suppressed) | `pending`, `sending` and `blocking` deliveries; crossings still waiting for a notification record; the newest crossing of an alert that still exists |
| Deleted alerts | `DATABASE__EVENT_RETENTION_DAYS` | Soft-deleted before the cutoff and no crossing remains | Alerts that are not deleted |
| Users, consent, linked characters, active alert configuration, market catalog | none | Never automatically; explicit user action only | |
| Login state, leases | TTLs | Expire in Redis | |

Redis stream messages can survive indefinitely before acknowledgement. When SQLite deletes a successful execution, it retains the idempotency key indefinitely in `job_completion_guards` in the same transaction. The supervisor checks both stores before running a handler. See [ADR 0024](../adr/0024-durable-completion-guards.md).

## Account deletion (not implemented)
No command or job deletes a user. `/eve-logout` only unlinks characters (above). A request to erase a person's data is therefore an **operator procedure on the host**, and it is manual and untested:

1. Verify the request comes from the Discord user themselves (a message from that account), and take a backup first ([backup and restore](../operations/backup-restore.md)).
2. Stop the application, or accept that a running alert may recreate rows.
3. In SQLite, for the user's `accounts_users.id` as `U`: remove the user's alerts' crossings and notifications, then the user's alerts (`market_alerts_events`, `market_alerts_alerts` where `owner_id = U`), the demand holders named `market-alerts:<demand_key>` of those alerts, the characters and the user row. Shared market data stays: it is keyed by market, not by user, and a market with no holders stops being collected on the next reconcile.
4. Pending deliveries disappear with the crossings; the Redis queues hold ids only, and a job for a removed id finds nothing and ends.
5. Backups keep the data until they expire. Expire backups on the schedule in [backup and restore](../operations/backup-restore.md); restoring an old backup restores the user.

Missing capability: an authorized, tested deletion command that does steps 3 and 4 in one transaction per module through ports, and a way to purge a user from existing backups. Both are open items for Phase 8.

