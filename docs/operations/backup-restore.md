# Backup and restore

Authoritative source for SQLite backup and restore procedures and recovery verification.

Status: tooling and its tests implemented in Phase 7 step 5. The drill against a real deployment, the off-host copy and recovery-time numbers on production data are the owner's to run: see [What was and was not tested](#what-was-and-was-not-tested).

## What is protected
SQLite is the source of truth ([ADR 0004](../adr/0004-sqlite-source-of-truth.md)): users, consent, linked characters, alerts, crossings, delivery state, schedules and the outbox. Redis is rebuildable and is **not** backed up: after a restore the application republishes unfinished work from SQLite ([Redis recovery](../architecture/redis.md#recovery-after-a-redis-loss)). Lost with Redis, by design: login state in progress (the user runs `/eve-login` again) and queued work that SQLite can recreate.

## Why not copy the file
The database runs in WAL mode. Copying only `companion.db` while the app runs can lose recent commits or copy a torn state. The tools below take one consistent snapshot with `VACUUM INTO` from a read-only connection (everything committed to the WAL is included), write it to `<name>.partial`, verify it, and only then rename it into place. The result is one standalone file with no `-wal` or `-shm`.

The image has no `sqlite3`; the commands are part of the binary and need no configuration or secrets:
```
companion db backup <database> <new-backup-file>
companion db verify <database-or-backup>
companion db restore <backup-file> <new-database-path>
```
`verify` checks `PRAGMA integrity_check`, `PRAGMA foreign_key_check`, that every recorded migration succeeded and is known to this build, and prints row counts of representative tables to compare against what you expect. A database written by a newer build is refused (use the build that wrote it); a database that lacks migrations is fine (they apply at the next start).

## Take a backup (the app keeps running)
```
bash scripts/backup.sh ./backups        # compose deployment; writes ./backups/companion-<UTC stamp>.db (mode 0600)
```
It creates the backup inside the data volume (`/app/data/backups`, last 7 kept; set `KEEP`), verifies it, and streams a copy to the host directory. Nothing stops the application. The backup refuses to overwrite an existing file; a crash leaves at most a `.partial` file, which the next run replaces.

Recommended: at least daily, and before every upgrade. Store copies off the host, on storage only the owner can read. The file holds Discord ids, EVE character ids and consent records, no tokens ([ADR 0012](../adr/0012-oauth-credential-retention.md)). Expire host copies after 30 days; deleted users stay in backups until then (see [data retention](../security/data-retention.md)).

## Restore
Restoring always goes into a **new** volume, so the old one stays as the rollback.
1. Stop the application: `docker compose stop companion`. Writers must be stopped; the script refuses otherwise.
2. `bash scripts/restore.sh ./backups/companion-<stamp>.db companion-restored-1`
   It refuses an existing volume name, a corrupt, foreign-key-violating or newer-schema backup, a target with `-wal` or `-shm` files, and any existing target database. On success it prints the elapsed time.
3. Switch: `COMPANION_DATA_VOLUME=companion-restored-1 docker compose up -d` (keep that variable set for later runs).
4. Check `/readyz`, then the verification below.
5. Keep the old volume until the restored system has run a full day. Rollback: stop, set `COMPANION_DATA_VOLUME` back, start.

If `restore.sh` reports a failed integrity check, nothing was published: try the previous backup. If every backup fails, see [disaster recovery](disaster-recovery.md).

## After a restore: what happens, and what to check
- Migrations missing from an older backup apply at start.
- Schedules (`scheduled_jobs`) resume from their stored due times; overdue ones run once, not once per missed interval.
- Redis starts empty: the application republishes jobs that were unfinished at backup time, keeps retry attempt counts and deadlines, and does not run jobs the backup records as succeeded or dead-lettered.
- Notifications: a crossing recorded as `sent` is never sent again. One recorded as `sending` (an unresolved claim) follows [ADR 0023](../adr/0023-durable-market-notification-attempts.md): it is **not** resent automatically.
- **A backup older than an accepted DM can predate it.** The restored database may show a crossing as `pending` that the user already received. The nonce (`eve:<event id>`) Discord receives is the same, but Discord only deduplicates nonces for a short time, so the user may get a duplicate. Before resuming sends after restoring an old backup, compare the restored `market_alerts_notifications` with recent DMs; if in doubt, leave the application stopped until you decide. This limit is inherent: SQLite is the only record of what was sent.
- Check: run `companion db verify` on the restored file and compare the printed row counts (`outbox`, `scheduled_jobs`, `accounts_users`, `market_alerts_alerts`) with the source; watch `outbox_pending` fall to zero in `/metrics`.

## Redis: AOF restart versus total loss
- **Container recreated, volume kept:** AOF replays; queues and leases continue. `scripts/compose-smoke.sh` checks that a key survives recreation.
- **Redis data lost** (volume deleted, flushed, new instance): the `epoch` key is missing, the dispatcher republishes unfinished jobs from SQLite and the supervisor recreates the consumer groups. Tested in `operations_e2e` (`losing_redis_after_the_commit_neither_loses_nor_repeats_work`) and the dispatcher tests.

## What was and was not tested
Tested automatically (`cargo test -p platform-storage --test backup`, `cargo test -p companion --test dbtool`): a backup of a database whose rows exist only in the WAL; refusal to overwrite; an interrupted backup (stale `.partial`); an unwritable destination; corrupt, missing and damaged inputs; a database from a newer build; restore into a fresh path with permissions 0600; refusal to restore onto a live database or next to stale WAL files; a corrupt backup publishing nothing; the restored database opens, migrates and answers readiness.

Not tested: the shell scripts against a running deployment with real credentials (the compose smoke test blocks at the Discord login), restore time on production-sized data, the off-host copy, and a drill with the real application. Run `DRILL=1 bash scripts/restore.sh <backup> drill-volume` once per backup scheme and record the elapsed time in [disaster recovery](disaster-recovery.md).
