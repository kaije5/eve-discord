# Disaster recovery

Authoritative source for recovery from Redis loss, host loss and data corruption.

Status: procedures and their automated tests implemented in Phase 7 steps 2 and 5 and moved to PostgreSQL in the PostgreSQL milestone (assignment 6). One production restore drill is recorded at the end of this page; recovery times at the target size are not measured.

Principle: PostgreSQL is the source of truth, Redis is rebuildable ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md), [ADR 0005](../adr/0005-redis-cache-and-jobs.md)); the SQLite-era [ADR 0004](../adr/0004-sqlite-source-of-truth.md) is superseded at cutover. Every procedure below ends with the same check: `/readyz` is 200, `outbox_pending` in `/metrics` falls to 0, and no `job attempt finished` log shows `result=permanent_failure` for work you expect to succeed.

| What was lost | Data lost | Procedure | Tested by |
|---|---|---|---|
| Redis container restarted, volume kept | none | nothing; AOF replays | `scripts/compose-smoke.sh` (key survives recreation) |
| Redis data lost or replaced | queued messages, leases, login states in flight, the dead-letter stream | restart the application (or wait: the dispatcher notices the missing `epoch` key). Unfinished jobs are republished from the database with their attempt counts and retry deadlines; consumer groups are recreated. Users mid-login run `/eve-login` again | `operations_e2e` (loss after commit, loss after send), dispatcher and platform-storage recovery tests |
| Application container or image broken | none | `docker compose up -d --build` from the last good revision; the volumes are untouched | compose smoke test |
| PostgreSQL container restarted or recreated, volume kept | none | nothing; the application's readiness turns 503 (`database`) and recovers when the server answers, without a restart. Requests in flight fail and retry | compose smoke test (data survives recreation; start-up fails cleanly with the database down and succeeds when it returns) |
| Database corrupt, or `postgres-data` volume lost | everything after the newest good backup | restore the newest backup that verifies into a new database ([backup and restore](backup-restore.md#restore)) | compose smoke test (restore drill), `platform-storage` migration tests |
| Host lost | everything after the newest off-host backup | new host, install, start `postgres`, restore a backup into a new database, restore configuration with a fresh Redis namespace, re-publish the Funnel path | not drilled |
| A bad upgrade | none if you took a backup first | stop, restore the backup taken before the upgrade into a new database and select it with `COMPANION_DB_NAME` and a fresh Redis namespace per [restore](backup-restore.md#restore), start the previous image. Migrations only add; a database migrated by the new build is refused by the old build (SQLx stops the start on a migration it does not know), so roll back to the database from before the upgrade | `platform-storage` migration tests (history check), restore script (newer-build refusal) |

## Restore fails its integrity check
1. `restore.sh` removed the database it created and changed nothing else; the live database is unchanged.
2. Try the next older backup. Each failure names the reason (checksum, `pg_restore` error, migration history, sequence, foreign key, newer build).
3. If the live database still opens, take a fresh backup from it first: `bash scripts/backup.sh`. A damaged database can often still be read; do not delete it.
4. If no backup verifies, stop and keep every volume and file. The application cannot repair a database; recovery from the raw data directory is manual PostgreSQL work outside this project.

## After any recovery: what to tell users
- Alerts created after the backup are gone; users recreate them. Alerts and consent from before are intact.
- A notification near the backup point may repeat or be missing; see [backup and restore](backup-restore.md#after-a-restore-what-happens-and-what-to-check).
- Rotate secrets if the host, not only a volume, was compromised: Discord bot token, EVE client secret, the encryption key ([secrets management](../security/secrets-management.md)). No OAuth token is stored, so no user has to re-authorize for security reasons.

## Targets and measurements
Recovery point is the age of the newest backup (recommended: daily, so up to 24 hours). Recovery time is dominated by pulling the image, restoring the dump and the Discord login at start-up. Measured restore times are recorded in [testing](../development/testing.md#capacity-and-recovery-measurements); production-sized restores are not measured.

First production measurement, 2026-12-20, on the deployed host (HACKTOP, PostgreSQL 17, Podman): after the cutover to PostgreSQL, `scripts/backup.sh` wrote a 681 KB dump of the migrated production data, and `DRILL=1 bash scripts/restore.sh` restored and verified it (migration checksums, sequences, foreign keys) in 4 s. The same cutover imported the 4.8 MB SQLite snapshot in 1.3 s and took about a minute from stopping the old application to `/readyz` returning 200. The database is far below the target size (1,000 users, 10,000 alerts), so these are floors, not planning figures.
