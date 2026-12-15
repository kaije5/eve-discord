# Disaster recovery

Authoritative source for recovery from Redis loss, host loss and data corruption.

Status: procedures and their automated tests implemented in Phase 7 steps 2 and 5. Recovery times on production data are not measured (see the end of this page).

Principle: SQLite is the source of truth, Redis is rebuildable ([ADR 0004](../adr/0004-sqlite-source-of-truth.md), [ADR 0005](../adr/0005-redis-cache-and-jobs.md)). Every procedure below ends with the same check: `/readyz` is 200, `outbox_pending` in `/metrics` falls to 0, and no `job attempt finished` log shows `result=permanent_failure` for work you expect to succeed.

| What was lost | Data lost | Procedure | Tested by |
|---|---|---|---|
| Redis container restarted, volume kept | none | nothing; AOF replays | `scripts/compose-smoke.sh` (key survives recreation) |
| Redis data lost or replaced | queued messages, leases, login states in flight, the dead-letter stream | restart the application (or wait: the dispatcher notices the missing `epoch` key). Unfinished jobs are republished from SQLite with their attempt counts and retry deadlines; consumer groups are recreated. Users mid-login run `/eve-login` again | `operations_e2e` (loss after commit, loss after send), dispatcher and platform-storage recovery tests |
| Application container or image broken | none | `docker compose up -d --build` from the last good revision; data volumes are untouched | compose smoke test |
| SQLite file corrupt, or volume lost | everything after the newest good backup | restore the newest backup that verifies ([backup and restore](backup-restore.md#restore)) | `platform-storage` backup tests |
| Host lost | everything after the newest off-host backup | new host, install, restore a backup into a new volume, restore configuration with a fresh Redis namespace, re-publish the Funnel path | not drilled |
| A bad upgrade | none if you took a backup first | stop, select the old volume and a fresh Redis namespace per [restore](backup-restore.md#restore), start the previous image. Migrations only add; a database migrated by the new build is refused by the old build (`verify` says so), so roll back to the volume from before the upgrade | `upgrading_from_migration_0008` (upgrade path), `a_database_from_a_newer_build_is_refused` |

## Restore fails its integrity check
1. `restore.sh` published nothing; the data volume is unchanged.
2. Try the next older backup. Each failure names the reason (`integrity_check`, foreign keys, newer schema).
3. If the live volume still opens, take a fresh backup from it first: `bash scripts/backup.sh`. A database with a failing integrity check can often still be read; do not delete it.
4. If no backup verifies, stop and keep every file. The application cannot repair a database; recovery from the raw files is manual SQLite work outside this project.

## After any recovery: what to tell users
- Alerts created after the backup are gone; users recreate them. Alerts and consent from before are intact.
- A notification near the backup point may repeat or be missing; see [backup and restore](backup-restore.md#after-a-restore-what-happens-and-what-to-check).
- Rotate secrets if the host, not only a volume, was compromised: Discord bot token, EVE client secret, the encryption key ([secrets management](../security/secrets-management.md)). No OAuth token is stored, so no user has to re-authorize for security reasons.

## Targets and measurements
Recovery point is the age of the newest backup (recommended: daily, so up to 24 hours). Recovery time is dominated by pulling the image, restoring the file and the Discord login at start-up. Measured restore times are recorded in [testing](../development/testing.md#capacity-and-recovery-measurements); production-sized restores are not measured.
