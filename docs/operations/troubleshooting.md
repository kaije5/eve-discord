# Troubleshooting

Authoritative source for common failures and their diagnosis.

Status: filled in Phase 7. Each entry starts from a symptom you can observe. Metric names are in `docs/operations/observability.md`; commands assume the Compose deployment (`docs/operations/deployment.md`).

For work that silently stops (ready but not evaluating or delivering), see the [monitoring runbook](monitoring-runbook.md).

## First look
```
docker compose ps
docker compose logs --tail 100 companion
curl -s http://127.0.0.1:8766/readyz
curl -s http://127.0.0.1:8766/metrics | grep -E '^(job_queue_depth|outbox_pending|market_data_age_seconds)'
```
`/healthz` says the process is alive. `/readyz` says PostgreSQL and Redis answer; a 503 names the failing dependency.

## The container restarts in a loop
Read the last log line before the exit.
- `discord login failed`: the bot token or application id is wrong or revoked. Fix the env file and `docker compose up -d`. The token is never printed.
- `cannot set up EVE login ... cannot build the HTTP client`: the image has no CA certificates. Rebuild from the current `Dockerfile` (`docker compose build --no-cache`).
- `invalid configuration` naming a key: fix that variable. Values are never echoed.
- A migration error: do not edit the database. Restore the backup taken before the upgrade (`docs/operations/backup-restore.md`).

## `/readyz` returns 503
The body names the failing probe.
- `redis`: Redis is down or unreachable. Check `docker compose ps redis`. The app keeps running and recovers by itself: when Redis comes back without its data the dispatcher republishes unfinished work from PostgreSQL (`docs/architecture/redis.md`). Nothing needs to be re-created by hand.
- `database`: PostgreSQL does not answer, or its migration history is not the one this build expects (a failed, altered, missing or newer migration). Check `docker compose ps postgres` and `docker compose logs postgres`, the free space of the `postgres-data` volume and the pool settings (`DATABASE__MAX_CONNECTIONS` must stay below the server's `max_connections` minus other clients). The application recovers by itself when the server comes back. The dependency is still named `sqlite` in the monitoring API and metric labels; it means the database.

## Alerts do not fire
1. `market_data_age_seconds` large, or `market_data_without_snapshot` above zero: the market was not fetched. Look for ESI trouble: `esi_requests_total` with an outcome other than `ok` and `esi_rate_limited_total`. The collector skips a market until a complete fetch exists; partial pages never produce a snapshot.
2. Fresh data but no crossing: check the alert's threshold and the market's region and type. Use `/alert list`.
3. Crossing recorded but no message: see "Notifications are not delivered".

## Notifications are not delivered
- `notifications_failed_total{outcome="terminal"}` rising: after retries a send is abandoned, for instance because the user closed their DMs or blocked the bot (Discord errors `50007`, `50278`). These are permanent and are never retried; the user must re-enable DMs.
- `outbox_pending` growing and `job_queue_depth` growing: a backlog, see below.
- Rate limited sends are delayed automatically; no action needed.

## Backlog (queue depth keeps growing)
Check `workers_active` against `workers_active_max`. If workers are saturated, the cause is usually slow ESI (many `esi_requests_total` retries) or a stuck Discord send. Do not delete Redis keys by hand; if Redis state looks wrong, restart Redis and let the recovery run.

## Redis lost its data
Expected after a volume loss or `FLUSHALL`. The application notices the missing epoch key, republishes unfinished jobs from PostgreSQL in batches and sets a new epoch. Look for `redis loss reconcile failed` warnings (it retries by itself) and watch `job_queue_depth` return to normal. Work that was already acknowledged is not repeated: idempotency keys protect it.

## Disk is filling
The database grows with market snapshots and events. The ten-minute retention job prunes them (`docs/security/data-retention.md`). If it is failing, `jobs_failed_total` rising and the "job attempt finished" log lines for the retention job show it. Backups are never rotated by the scripts; the host copies are yours to expire. Check the size of the `postgres-data` volume and the dump directory.

## The database is slow or queries wait
Four metrics show contention (all in `/metrics`):
- `db_pool_connections{state="in_use"}` at `db_pool_max_connections` and `db_acquire_duration_seconds` rising: the pool is exhausted. A caller waits `DATABASE__ACQUIRE_TIMEOUT_MS` (5 s) and then fails. Look for a stuck request holding a transaction (`pg_stat_activity` shows `idle in transaction`; the server ends such a session after `DATABASE__IDLE_IN_TRANSACTION_TIMEOUT_MS`), before raising the pool.
- `db_lock_waiting_sessions` above zero for more than a scrape or two: sessions are waiting on a row lock. A wait over `DATABASE__LOCK_TIMEOUT_MS` rolls the transaction back as retryable and counts in `db_transaction_rollbacks_total{cause="lock_timeout"}`. The server also logs each wait over 1 s (`log_lock_waits`), with both statements.
- `db_deadlocks_total` and `db_transaction_rollbacks_total{cause="deadlock"}`: the server resolved a deadlock and the application ran the whole transaction again (`db_transaction_retries_total`). A steady trickle is expected under concurrent reservations; a climbing rate is a bug in lock order: report it with the server log lines.
- `db_transaction_rollbacks_total{cause="serialization_failure"}`: the same, for the few serializable transactions.
Statements slower than 1 s are in `docker compose logs postgres`.

## Restoring from backup
See `docs/operations/backup-restore.md` and, for a lost host, `docs/operations/disaster-recovery.md`.
