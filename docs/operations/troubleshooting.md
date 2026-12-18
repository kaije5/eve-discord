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
`/healthz` says the process is alive. `/readyz` says SQLite and Redis answer; a 503 names the failing dependency.

## The container restarts in a loop
Read the last log line before the exit.
- `discord login failed`: the bot token or application id is wrong or revoked. Fix the env file and `docker compose up -d`. The token is never printed.
- `cannot set up EVE login ... cannot build the HTTP client`: the image has no CA certificates. Rebuild from the current `Dockerfile` (`docker compose build --no-cache`).
- `invalid configuration` naming a key: fix that variable. Values are never echoed.
- A migration error: do not edit the database. Restore the backup taken before the upgrade (`docs/operations/backup-restore.md`).

## `/readyz` returns 503
The body names the failing probe.
- `redis`: Redis is down or unreachable. Check `docker compose ps redis`. The app keeps running and recovers by itself: when Redis comes back without its data the dispatcher republishes unfinished work from SQLite (`docs/architecture/redis.md`). Nothing needs to be re-created by hand.
- `database`: the SQLite file is missing, locked for longer than the busy timeout, or migrations are not applied. Check the data volume and free disk space.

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
Expected after a volume loss or `FLUSHALL`. The application notices the missing epoch key, republishes unfinished jobs from SQLite in batches and sets a new epoch. Look for `redis loss reconcile failed` warnings (it retries by itself) and watch `job_queue_depth` return to normal. Work that was already acknowledged is not repeated: idempotency keys protect it.

## Disk is filling
SQLite grows with market snapshots and events. The ten-minute retention job prunes them (`docs/security/data-retention.md`). If it is failing, `jobs_failed_total` rising and the "job attempt finished" log lines for the retention job show it. Backups in the volume keep the last seven copies; the host copies are yours to rotate.

## Restoring from backup
See `docs/operations/backup-restore.md` and, for a lost host, `docs/operations/disaster-recovery.md`.
