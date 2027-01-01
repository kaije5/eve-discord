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

## Cutover to the Go backend (rehearsed on synthetic data)

> **One-time procedure, now history.** The cutover has been carried out and the Rust backend is retired ([ADR 0045](../adr/0045-retire-the-rust-backend.md)). This section records what was rehearsed and is not a routine; steps that stop or restore "Rust" cannot be followed any more. Routine backup, restore and recovery checks are the sections above and [Verify a Go-era backup](#verify-a-go-era-backup-without-touching-production-g08).

> **Status: REHEARSED TWICE ON SYNTHETIC DATA (2026-12-30). NOT rehearsed on real data. No switch is authorised.** One run aborted and rolled back, one switched. Every command, output and time below comes from `bash scripts/rehearse-cutover.sh` ([testing](../development/testing.md#cutover-rehearsal-g066)) against disposable PostgreSQL 17 and Redis 7 containers holding an invented L02 (`v0.1.0-rc.6`, migrations 0001 to 0050) database of about 80 rows. The owner has not approved a rehearsal copy of production data, so nothing here was run on one and **no timing is a real-data timing**: [what remains unproved](#not-proved-yet). G07 is a separate owner decision.

The tool is `backend/cmd/cutover` ([ADR 0044](../adr/0044-cutover-ledger-and-retirement.md)). It runs against a **restored copy**, never the live database, and is a dry run unless told to apply. It is not in the Go image: build it from the same commit as the candidate image with `cd backend && go build -trimpath -o cutover ./cmd/cutover` (the `companion` binary comes from the same commit; whether to ship `cutover` in the image stays open). Connection strings come from the environment (`CUTOVER_DATABASE_URL`, `CUTOVER_REDIS_URL`), never from arguments, and are never printed.

What it does, in one transaction per phase (prepare, fence, grants, schedules, outbox, notifications, executions, verify, complete): archives and removes Rust-era outbox rows that could still publish, run or recover; cancels unsent notifications; settles a send whose outcome is unknown as failed and quarantines it (never resent); closes attempts left running; marks every grant `needs_reauth` with a new generation and removes grant schedules; restarts overdue schedules at the cutover boundary; proves business tables unchanged; and only then writes the completion marker the Go server waits for. Reservations, holds, pending releases and purges, reminders and every business record are carried forward untouched.

### Before the window

1. Stop the Rust backend and disable its restart. Wait for it to drain, so that no notification is left in `blocking` (the tool refuses while one is) and nothing is running. Write down the time: it is the start of the downtime.
2. Take the final backup and restore it into a **new** database. Keep the original database, the Rust image digest, the configuration and the keys protected and unchanged: they are the rollback.
   ```
   COMPANION_ENV_FILE=$HOME/.config/eve-companion/production.env \
   COMPOSE="docker compose --env-file $COMPANION_ENV_FILE -p eve-companion" bash scripts/backup.sh ./backups
   COMPOSE="docker compose --env-file $COMPANION_ENV_FILE -p eve-companion" bash scripts/restore.sh ./backups/companion-<stamp>.dump eve_cutover_1
   ```
   (The rehearsal ran the same two scripts unchanged, with `COMPOSE` pointing at `scripts/rehearsal/compose-shim.sh`, which maps `ps`, `exec` and `config` onto a throwaway container.) `restore.sh` refuses a backup whose migration checksum is not the shipped file's, and removes the database it created:
   ```
   restore: migration 50 in the backup has a different checksum than the shipped file; the application would refuse it at startup
   ```
3. Choose a Redis namespace that was never used and is not the legacy one, for example `eve-go-<new UUID>`. The legacy namespace is the value in the Rust environment file.
4. Dry run against the restored copy (writes nothing, not even its ledger). The role must see other sessions (a superuser or a member of `pg_read_all_stats`), or the tool cannot show there is no writer and refuses.
   ```
   CUTOVER_DATABASE_URL=… CUTOVER_REDIS_URL=… ./cutover \
     -expect-database eve_cutover_1 -legacy-namespace <legacy> -new-namespace <fresh> \
     -migrations-dir migrations/postgres            # add -json for a machine-readable report
   ```
   Exit 0 means nothing blocks an apply; 1 lists the blockers (a wrong database name, a migration history that is not exactly the shipped one, another session on the database, a live consumer in the legacy Redis namespace, a used or identical namespace, an effect with no rule, a pending block repair, uncertain sends). Observed on the synthetic copy, first without accepting the uncertain sends (exit 1, 55 ms):
   ```
   cutover dry-run on database "eve_cutover_a": state not-started
   pending effects (kind, class, what the cutover does, count)
     outbox       not_started              retire      3
     outbox       uncertain_send           quarantine  2
     outbox       already_finished         retire      1
     notification uncertain_send           quarantine  1
     obligation   pending_purge            carry       1
     obligation   pending_removal          carry       1
     grant        reset_to_reauthorisation reset       2
     schedule     grants_sync_removed      retire      1
     …
   writers seen: 0 other session(s), 0 active legacy consumer(s), 2 running attempt(s)
   BLOCKED
     - uncertain: 4 send(s) may already have left the system; they are quarantined and never resent, and an apply needs --accept-uncertain to say so
   ```
5. Read the **uncertain sends** line. These are sends that may already have reached a person (a claim that was in flight when Rust stopped, a send attempt that never reported). The tool quarantines them and never resends. Compare them with recent Discord messages if you need to know what was delivered, then pass `-accept-uncertain`. With it, the dry run exits 0 (49 ms) and ends `nothing blocks an apply with these options. Nothing was changed.`
6. Compare the counts with the rehearsal. Abort on any class that differs without a reason. (Rehearsal counts: 15 classes, 29 effect lines; the full report is `reports/dryrun-b.json` of the rehearsal output directory.)

### Apply

```
CUTOVER_DATABASE_URL=… CUTOVER_REDIS_URL=… ./cutover \
  -expect-database eve_cutover_1 -legacy-namespace <legacy> -new-namespace <fresh> \
  -migrations-dir migrations/postgres -apply -confirm-database eve_cutover_1 -accept-uncertain
```
Observed (128 ms on the synthetic copy, exit 0): `cutover apply on database "…": state complete` and `phases done: prepare, fence, grants, schedules, outbox, notifications, executions, verify, complete`. Facts checked on the copy afterwards by SQL, with the values the rehearsal expects: no outbox row pending, no attempt running, no notification `pending` or `sending`, one send quarantined (`failed`, `unconfirmed by cutover`), every grant `needs_reauth`, no grant schedule, the purge and the removal still owed, both completion guards still present, and a digest of every business and obligation table identical to the source.

An apply without `-accept-uncertain` exits 1 and writes nothing, not even the ledger. The run can be interrupted at any point (a lost session, a killed process, a power cut). **Run the same command again**: finished phases are skipped, an unfinished one was rolled back whole, and the result equals an uninterrupted run. The completion marker is the last write. Until it exists the Go server refuses to start. A repeat after completion changes nothing and exits 0 (38 ms observed). If a run says `work after the fence`, something wrote to the copy after the fence (a process that should have been stopped): stop the writer and restore a fresh copy if in doubt.

### Start Go

Set, in the Go environment file: `EVE_COMPANION__DATABASE__URL` to the restored copy, `EVE_COMPANION__REDIS__KEY_NAMESPACE` to the fresh namespace, `EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true` and a Go-era `EVE_COMPANION__SECURITY__ENCRYPTION_KEY`. Keep external sends, sync and ingress gated until the checks pass.

- With the gate on, the server checks the marker, and that it names this namespace, before it migrates or opens a pool. A missing marker or another namespace fails the start (`cutover: the completion marker names a different Redis namespace …`). This is the rehearsed abort trigger.
- Without an encryption key the server refuses to start and prints no secret (`EVE_COMPANION__SECURITY__ENCRYPTION_KEY` is named, never its value). A Go-era key seals every new grant; Rust-sealed rows are never opened (they stay `needs_reauth` until fresh consent), and a grant sealed by a key that is no longer configured is left alone, not reset.
- **At start the server now finishes what the Rust backend left owed**: pending character removals, then pending grant purges (the Rust backend did the first at start and swept purges hourly; the Go build had neither, found by this rehearsal and fixed with a test). A cleanup that fails (the rehearsal made the stock table unavailable) logs a warning, does not stop the start, and stays owed for the next start or disconnect. A periodic purge sweep is still not ported, and with `GRANTS__ENABLED=false` carried purges are not run.
- Observed on the synthetic copy: `/readyz` 200 138 ms after the process started; `companion work-report` (46 ms) lists no legacy outbox row pending and nothing running; `companion healthcheck` 0.

Then open once, in stages, as in the [release window](release.md#go-cutover-window-rehearsed-on-synthetic-data). Every user signs in and grants access again: grants keep their rows but cannot sync until fresh consent.

### Fresh Redis after the reset

Redis holds no truth. After `FLUSHALL` the Go server started again in 142 ms, `/readyz` was 200, and it republished nothing from the Rust era: the count of Rust-era executions stayed at 7 and no legacy outbox row became pending. The in-process rehearsal also advances the clock and shows recurring market collection continuing from PostgreSQL alone, and no message sent twice.

### A Go-era backup restores without Rust

```
bash scripts/backup.sh ./backups                               # of the Go-era database, after the window
env -i HOME=$HOME PATH=/usr/local/bin:/usr/bin:/bin bash scripts/restore.sh ./backups/companion-<stamp>.dump eve_go_restore
```
The second command ran with a `PATH` that has no `cargo`, `rustc` or `rustup` (the script checked that first and would have stopped), and no Rust binary or image exists in the rehearsal. Checksums matched, and the restored copy then reported, read-only, `already-complete` with exit 0 when the tool was run with the marker's namespace (`-new-namespace <the one the marker names>`; any other namespace prints `BLOCKED - namespace: the completion marker is bound to a different Redis namespace`, exit 1). Its business and obligation tables were identical to the source. Two behaviours to know: with `REQUIRE_CUTOVER=true` a fresh namespace is refused (the gate is for the window; switch it off, or remove it, once the window has been accepted and before any later restore), and with the gate off Go started on the restored copy with a fresh namespace in 151 ms. The Go-era restore uses the same `restore.sh` and the same checks as for Rust-era backups, so the encryption key must be restored to the host separately as before.

### Abort and rollback

Rehearsed in run A, which applied the cutover on a copy and then aborted before Go accepted anything (trigger: Go refused a namespace the marker does not name). Steps and what was proved:

1. Stop Go. Keep the copy and its `cutover` schema for diagnosis if you want it (the rehearsal dropped it): `DROP DATABASE eve_cutover_1 WITH (FORCE)`.
2. Delete the keys under the fresh namespace if any (`redis-cli --scan --pattern '<fresh>:*'`). The legacy namespace is never touched.
3. Prove the original is the original: a plain-format `pg_dump` of it was byte-identical before and after (ignoring pg_dump's random `\restrict` token), the carried tables had the same digest, the legacy Redis canary key was still there, and the backup taken before the window still restored (`DRILL=1 bash scripts/restore.sh <that backup> drill_db`, checks included).
4. Switch back to the original database and the Rust image with yet another unused Redis namespace and follow the [restore steps](#restore) 3 to 5.

Observed rollback on the synthetic copy: 4.0 s including the drill restore. **Before Go has written or sent anything only.** After Go has written: do not point Rust at the copy. See the plan's [abort and rollback](../superpowers/plans/2026-12-28-go-migration.md#abort-and-rollback).

### Observed times (synthetic copy, about 80 rows, 216 KB dump, one machine)

| Phase | Run | Time |
|---|---|---|
| Backup (`backup.sh`) | A, B | 0.57 s, 0.50 s |
| Restore into a new database (`restore.sh`, checks included) | A, B | 2.1 s, 2.0 s |
| Dry run (unaccepted, accepted) | A | 55 ms, 49 ms |
| Apply | A, B | 122 ms, 128 ms |
| Repeat of the apply | B | 38 ms |
| Go start to `/readyz` 200 | B | 138 ms |
| Work report, health check | B | 60 ms, 7 ms |
| Fresh Redis: flush, then ready again | D | 170 ms, 142 ms |
| Backup and restore of the Go-era database | E | 0.56 s, 6.3 s (3.1 s and 3.3 s in two earlier runs; the spread is the machine) |
| Rollback including the drill restore | A | 4.0 s |
| **Downtime, Rust stopped to Go ready (final backup, restore, dry run, apply, start)** | B | **3.1 s** |

The downtime of a real window is dominated by what is not measured here: draining Rust, copying the backup off the host, checking the counts by a person, and the restore and apply of a database of real size (the production database was 4.8 MB and restored in 4 s on 2026-12-20, without the cutover phases). **Real-data timing is not yet measured.**

### After the cutover

The `cutover` schema stays in the database. It holds the archive of every retired outbox row, notification, attempt, schedule and grant generation, with their classes. Query it to answer "was this sent" or "why did this job not run". Its copies of job payloads may contain Discord and character identifiers, so it follows the retention of the database. Drop it (`DROP SCHEMA cutover CASCADE`) only when the owner decides the audit is no longer needed, and never before the marker is no longer required (the gate reads it at every start).

### Not proved yet

Kept as a list on purpose: none of it is shown, and G07 needs it.

- A run on a restored copy of **real** data: its sizes and timings (dry run, apply, restore, verify, rollback, downtime), the sizes of the retired archives, and the pending-effect classes real data holds.
- The behaviour with the Rust backend's **real Redis key layout**: the active-consumer check reads streams under `<legacy namespace>:` and was tested only against synthetic streams and a canary key.
- Outbox event types written by the deployed Rust image that are not in the L02 registry (the dry run reports them as unclassified and an apply refuses).
- The deployed Rust image. The rehearsal never ran it: the source database is a synthetic seed on the shared schema, written by the Go migrator, so a Rust-side `_sqlx_migrations` quirk or a Rust-written row shape that the seed does not imitate is not covered.
- A real process kill, a lost network and a power cut (only their database effect is simulated in the interruption matrix).
- Real Discord, EVE SSO and ESI: no message, login or sync was exercised against them. The binary runs pointed ESI at a closed port, set no Discord public key and had nothing pending to send; network egress was not otherwise blocked.
- The candidate **image**: the rehearsal ran `go build` binaries, not the image digest that will be deployed, and `cutover` is not in the image.
- Monitoring after the switch: the Go build registers `SampleMonitoring` (G06.7E), so the Rust-era `monitoring-sample` schedule keeps running after the switch, and `grants.rotate_keys` (G06.7B) is registered too. Retention is ported (G06.7C): the Go build registers `RunRetention`, and the Rust-era `retention` schedule, which the switch keeps enabled with its next run at the boundary, runs it. `SyncStaticData` is registered (G06.7D): the existing `sde-sync` schedule is rewritten at the first Go start and the stored catalog fingerprint, written in the Rust format, makes that first run a single index request when the release is unchanged.
- The periodic purge sweep and key rotation in Go (`grants.rotate_keys`, G06.7B) are covered by tests and by the parity run, not by the rehearsal: the rehearsal did not run them. The Rust-sealed credentials the switch leaves behind are passed over by the rotation (the player connects again), never rewritten.
- Live sends after the switch (a private test DM, blocked-recipient behaviour), the first successful sync after fresh consent against real EVE, and a full day of observation.

## Verify a Go-era backup without touching production (G08)

After a backup of the running Go database, `bash scripts/verify-go-recovery.sh DUMP [LIVE_FINGERPRINT]` proves in disposable containers that it restores (checksum, migration history and checksums, sequences, foreign keys), that every non-volatile table and ISK sum equals the live database, that Go starts on a copy **scrubbed of all grants** with placeholder credentials and nothing reachable, and that an emptied Redis is rebuilt from PostgreSQL. The live fingerprint is the output of the `fingerprint` query in the script run read-only on the live database right after the dump. Run it from a checkout with the Go toolchain and Podman or Docker. It never sends to Discord or EVE. Evidence of the first run: [G08 gate](../development/g08-retirement.md#fresh-go-backup-isolated-restore-redis-reconstruction-2026-12-31-0030-to-0045-cet).
