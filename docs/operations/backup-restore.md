# Backup and restore

Authoritative source for PostgreSQL backup and restore procedures and recovery verification.

Status: PostgreSQL scripts and their Compose smoke checks implemented in the PostgreSQL milestone (assignment 6, [ADR 0033](../adr/0033-postgresql-and-checked-sql.md)). The drill against a real deployment, the off-host copy and recovery times on production data are the owner's to run: see [What was and was not tested](#what-was-and-was-not-tested).

## What is protected
PostgreSQL is the source of truth: users, consent, linked characters, encrypted grants, alerts, crossings, stock, trips, obligations, delivery state, schedules and the outbox. Redis is rebuildable and is **not** backed up: after a restore the application republishes unfinished work from the database ([Redis recovery](../architecture/redis.md#recovery-after-a-redis-loss)). Lost with Redis, by design: login state in progress (the user runs `/eve-login` again) and queued work that the database can recreate.

A backup holds personal data (Discord ids, EVE character ids, consent) and the **encrypted** grant tokens. The grant encryption key (`EVE_COMPANION__SECURITY__ENCRYPTION_KEY`) is not in it. Keep the key and the backups in different places: a backup alone cannot be decrypted, and a restore without the key loses every grant (users reconnect).

## Why `pg_dump`, not a copy of the data directory
Copying the data directory of a running server gives a torn state. `pg_dump` reads one transaction snapshot, so the file is consistent as of a single instant while the application keeps writing. The script uses the custom format (compressed, listable, restorable table by table) with no owner or ACL entries, so a restore does not depend on role names.

## Take a backup (the app keeps running)
```
bash scripts/backup.sh ./backups        # writes ./backups/companion-<UTC stamp>.dump and a .sha256 file
```
The script dumps the database the application is configured for: it reads the name from the rendered Compose configuration (the application URL), so a `COMPANION_DB_NAME` set in `.env`, in an `--env-file` or in the shell after a restore switch is honoured and the superseded database is never dumped. Use the same `--env-file` as the deployment if the environment file is not `.env`: `COMPOSE="docker compose --env-file $COMPANION_ENV_FILE" bash scripts/backup.sh`. The script stops, without dumping, when it cannot tell the database.

The directory is created mode 0700 and the files 0600. The script writes `<name>.partial`, lists the dump with `pg_restore --list`, refuses to publish one that has no migration history, reads the whole archive back with `pg_restore` (a damaged data section passes the listing but fails this read), renames it into place and writes the checksum. A failed run leaves nothing but a removed partial file. It never rotates or deletes earlier backups: expiring them is yours to do, by hand.

Recommended: at least daily, and before every upgrade. Copy each backup to storage only the owner can read, off the host, and check that copy against the `.sha256` file. Expire host copies after 30 days; deleted users stay in backups until then (see [data retention](../security/data-retention.md)).

## Restore
Restoring always goes into a **new database** on the same server, so the old one stays as the rollback.
1. `bash scripts/restore.sh ./backups/companion-<stamp>.dump eve_restore_1`
   It checks the checksum file beside the backup, creates the empty database, runs `pg_restore --exit-on-error`, then verifies the result: the migration history is present and has no failed row, every identity sequence is ahead of its rows (so the next insert cannot collide), every foreign key is validated, the backup is not from a newer build than this checkout, and the checksum of every migration in its history equals the shipped file's (the application refuses a history whose checksum differs, so a backup that fails here could not start). It prints the table and migration counts and the elapsed time.
   It refuses: a PostgreSQL service that is not running, a database name that already exists, a damaged backup, any `pg_restore` error and any failed check. A failed restore removes its own database and touches nothing else. The live database is never opened for writing.
2. Stop the application: `docker compose stop companion`. Writers must be stopped before the switch.
3. **Select a fresh Redis namespace.** Set `EVE_COMPANION__REDIS__KEY_NAMESPACE` in the env file to a never-used value, for example `eve-restore-<new UUID>`, and record the previous value. Redis AOF survives a database switch. Its old `epoch` would skip recovery even if messages present at backup time have since been acknowledged. Leave other namespaces intact.
4. Review potential post-backup sends as described below while the application is stopped. Set `COMPANION_DB_NAME=eve_restore_1` in the env file, then `docker compose up -d --force-recreate companion`. Check `/readyz` and the recovery evidence below.
5. Keep the old database until the restored system has run a full day. For rollback, stop the application, switch `COMPANION_DB_NAME` back and repeat steps 3–4 with another unused namespace.

`DRILL=1 bash scripts/restore.sh <backup> drill_db` restores, verifies, prints the time and removes the database: use it to rehearse. If `restore.sh` fails a check, nothing was switched: try the previous backup. If every backup fails, see [disaster recovery](disaster-recovery.md).

Restoring onto a **new host or an empty server**: start the stack (`docker compose up -d postgres`), then restore into a database name of your choice and set `COMPANION_DB_NAME` to it. The database the image creates on first start (`eve_companion`) stays empty and unused.

## After a restore: what happens, and what to check
- Migrations missing from an older backup apply at start. A backup from a newer build is refused by the restore script.
- Schedules (`scheduled_jobs`) resume from their stored due times; overdue ones run once, not once per missed interval.
- The new Redis namespace starts empty: the application republishes jobs that were unfinished at backup time, keeps retry attempt counts and deadlines, and does not run jobs the backup records as succeeded or dead-lettered.
- Notifications: a crossing recorded as `sent` is never sent again. One recorded as `sending` (an unresolved claim) follows [ADR 0023](../adr/0023-durable-market-notification-attempts.md): it is **not** resent automatically.
- **A backup older than an accepted DM can predate it.** The restored database may show a crossing as `pending` that the user already received. The nonce (`eve:<event id>`) Discord receives is the same, but Discord only deduplicates nonces for a short time, so the user may get a duplicate. Before resuming sends after restoring an old backup, compare the restored `market_alerts_notifications` with recent DMs; if in doubt, leave the application stopped until you decide. This limit is inherent: the database is the only record of what was sent.
- Check: compare the row counts the script prints with the source, and watch `outbox_pending` fall to zero in `/metrics`.

## Redis: AOF restart versus total loss
- **Container recreated, volume kept:** AOF replays; queues and leases continue. `scripts/compose-smoke.sh` checks that a key survives recreation.
- **Redis data lost** (volume deleted, flushed, new instance): the `epoch` key is missing, the dispatcher republishes unfinished jobs from PostgreSQL and the supervisor recreates the consumer groups. Tested in `operations_e2e` (`losing_redis_after_the_commit_neither_loses_nor_repeats_work`) and the dispatcher tests.

## The SQLite tools (removed)
`companion db backup|verify|restore` read and wrote the SQLite files of the old store. They served the cutover ([cutover plan](../superpowers/plans/2026-12-18-postgresql.md#cutover-and-rollback--release-operator-only)) and were removed on 2026-12-21 together with the transfer tool, after the rollback window closed. A rollback to SQLite is no longer possible; restore a PostgreSQL backup instead.

## What was and was not tested
`bash scripts/test-backup-script.sh` (run in CI, no containers) checks `scripts/backup.sh` against a fake `compose`: it publishes a dump when `pg_restore --list` exits 1 after a complete listing, as podman reports it when the listing stops reading stdin; it refuses an empty listing and one without migration history, refuses a dump whose data section cannot be read back, and leaves no `.partial` file after a refusal. `bash scripts/test-restore-script.sh` (run in CI, starts only the `postgres` service) restores a synthetic backup and refuses one whose migration checksum differs from the shipped file.

Tested by the Compose smoke test (`bash scripts/compose-smoke.sh`, run in CI), against a synthetic database the application created and migrated itself: a backup taken while the application is stopped at its Discord login; permissions 0700 and 0600; a restore into a fresh database that passes the verification above; refusal to restore over an existing database; refusal of a backup that fails its checksum; no database left behind after a refusal or a drill; the database surviving container recreation; and start-up failing with a storage error, with no password in the output, while the database is down, then succeeding once it returns.

Drilled on the deployed host on 2026-12-20 with the migrated production data: backup, then `DRILL=1 bash scripts/restore.sh`, 4 s, all checks passed (see [disaster recovery](disaster-recovery.md#targets-and-measurements)).

Not tested: a backup of a database that is under write load, restore time at the target size (the production database is 4.8 MB), the off-host copy, and a drill with real credentials (the fake-credential smoke test stops at the Discord login). Run `DRILL=1 bash scripts/restore.sh <backup> drill_db` against the first real backup and record the elapsed time in [disaster recovery](disaster-recovery.md).

## Cutover to the Go backend (draft, not yet rehearsed)

> **Status: DRAFT. Not rehearsed.** The tool behind these steps ([ADR 0044](../adr/0044-cutover-ledger-and-retirement.md)) is tested only on synthetic data in disposable containers. No step below has been run on a restored copy of production data, and none may be run against the live database. G06.6 rehearses them twice (one abort, one switch) and replaces this banner with the measured times and the corrections it finds. G07 is a separate owner decision.

The tool is `backend/cmd/cutover`. It runs against a **restored copy**, never the live database, and is a dry run unless told to apply. It is not in the Go image: build it from the same commit as the candidate image, with `cd backend && go build -trimpath -o cutover ./cmd/cutover` (whether to ship it in the image is a G06.6 decision). Connection strings come from the environment (`CUTOVER_DATABASE_URL`, `CUTOVER_REDIS_URL`), never from arguments.

What it does, in one transaction per phase (prepare, fence, grants, schedules, outbox, notifications, executions, verify, complete): archives and removes Rust-era outbox rows that could still publish, run or recover; cancels unsent notifications; settles a send whose outcome is unknown as failed and quarantines it (never resent); closes attempts left running; marks every grant `needs_reauth` with a new generation and removes grant schedules; restarts overdue schedules at the cutover boundary; proves business tables unchanged; and only then writes the completion marker the Go server waits for. Reservations, holds, pending releases and purges, reminders and every business record are carried forward untouched. Details and the reasons: [ADR 0044](../adr/0044-cutover-ledger-and-retirement.md).

### Before the window

1. Stop the Rust backend and disable its restart. Wait for it to drain, so that no notification is left in `blocking` (the tool refuses while one is) and nothing is running.
2. Take the final backup ([above](#take-a-backup-the-app-keeps-running)) and restore it into a **new** database with `scripts/restore.sh`. Keep the original database, the Rust image digest, the configuration and the keys protected and unchanged: they are the rollback.
3. Choose a Redis namespace that was never used and is not the legacy one, for example `eve-go-<new UUID>`. The legacy namespace is the value in the Rust environment file.
4. Run the dry run against the restored copy:
   ```
   CUTOVER_DATABASE_URL=… CUTOVER_REDIS_URL=… ./cutover \
     -expect-database eve_restore_1 -legacy-namespace <legacy> -new-namespace <fresh> \
     -migrations-dir migrations/postgres
   ```
   Add `-json` for a machine-readable report. It writes nothing, not even its ledger. Read the counts by data class and the pending effects with the action it would take for each. Exit status 0 means nothing blocks an apply; 1 lists the blockers (a wrong database name, a migration history that is not exactly the one this build ships, another session on the database, a live consumer in the legacy Redis namespace, a used or identical namespace, an effect with no rule, a pending block repair, uncertain sends). The role must see other sessions (a superuser or a member of `pg_read_all_stats`), or the tool cannot show there is no writer and refuses.
5. Read the **uncertain sends** line. These are sends that may already have reached a person (a claim that was in flight when Rust stopped, a send attempt that never reported). The tool quarantines them and never resends. Compare them with recent Discord messages if you need to know what was delivered, then pass `-accept-uncertain` to say you accept it.
6. Compare the counts with the rehearsal. Abort on any class that differs without a reason.

### Apply

```
CUTOVER_DATABASE_URL=… CUTOVER_REDIS_URL=… ./cutover \
  -expect-database eve_restore_1 -legacy-namespace <legacy> -new-namespace <fresh> \
  -migrations-dir migrations/postgres -apply -confirm-database eve_restore_1 -accept-uncertain
```

The run can be interrupted at any point (a lost session, a killed process, a power cut). **Run the same command again**: finished phases are skipped, an unfinished one was rolled back whole, and the result equals an uninterrupted run. The completion marker is the last write. Until it exists the Go server refuses to start. A repeat after completion changes nothing and exits 0.

If a run says `work after the fence`, something wrote to the copy after the fence (a process that should have been stopped). The tool refuses and touches nothing, because that is new work. Stop the writer, decide what to do with its rows, and restore a fresh copy if in doubt.

### Start Go

Set, in the Go environment file: `EVE_COMPANION__DATABASE__URL` to the restored copy, `EVE_COMPANION__REDIS__KEY_NAMESPACE` to the fresh namespace, `EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true` and a Go-era encryption key. With the gate on, the server checks the marker and that it names this namespace before it migrates or opens a pool; a missing marker or a different namespace fails the start. Verify readiness, internal routes, auth rejection and the zero-legacy-publication report from [release](release.md#go-cutover-window-draft-not-yet-rehearsed) before opening ingress. Every user signs in and grants access again: grants keep their rows but cannot sync until fresh consent.

### Abort and rollback

Before Go accepts a write or sends anything: stop Go, keep the restored copy and its `cutover` schema for diagnosis, switch back to the original database and the Rust image with yet another unused Redis namespace, and follow the [restore steps](#restore) 3–5. After Go has written: do not point Rust at the copy. See the plan's [abort and rollback](../superpowers/plans/2026-12-28-go-migration.md#abort-and-rollback).

### After the cutover

The `cutover` schema stays in the database. It holds the archive of every retired outbox row, notification, attempt, schedule and grant generation, with their classes. Query it to answer "was this sent" or "why did this job not run". Its copies of job payloads may contain Discord and character identifiers, so it follows the retention of the database. Drop it (`DROP SCHEMA cutover CASCADE`) only when the owner decides the audit is no longer needed, and never before the marker is no longer required (the gate reads it at every start).

### Not proved yet

- A run on a restored copy of real data, its timing, and the sizes of the retired archives.
- The behaviour with the Rust backend's real Redis key layout: the active-consumer check reads streams under `<legacy namespace>:` and was tested only against synthetic streams.
- Outbox event types written by the deployed Rust image that are not in the L02 registry (the dry run reports them as unclassified and an apply refuses).
- Packaging of the tool in the image, and a Go-era backup restore without Rust (G06.6).
