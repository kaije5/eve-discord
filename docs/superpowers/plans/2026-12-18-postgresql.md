# PostgreSQL migration between P05 and P06

[ADR 0033](../../adr/0033-postgresql-and-checked-sql.md) · [Roadmap](../../product/expansion-roadmap.md)

The owner waived the live pilot rehearsal on 2026-12-18. Keep the automated
regressions and restore checks. No spike or live EVE or Discord calls.
The deployed source was at SQLite version 10 on inspection. Main has versions
1–23 and 50 application tables. Recheck the version at cutover.

## Assignments and dependencies

Give each agent its numbered section, this document and AGENTS.md. Work on
disposable databases only. Keep secrets, database contents and backups out of
Git and logs. Each agent returns changed files, failing and passing test
evidence, remaining risks and any changes needed outside its ownership.
Only the release operator touches live data.

### Launch order

Start from the local branch `feat/postgresql-sqlx`. Use a separate checkout per
assignment. Merge handoffs into that branch before launching dependent work.
Replace N in this prompt with the assignment number.

> Implement assignment N in docs/superpowers/plans/2026-12-18-postgresql.md.
> Read the shared constraints and ADR 0033 first. Work only in the assigned
> area, write failing tests first, use synthetic fixtures and disposable services,
> and return evidence plus handoff details. Do not deploy or access live backups.

1. Launch **1** first. Review the initial schema in
   `migrations/postgres/0001_baseline.sql` and extend
   `scripts/check-postgres-schema.sh`. Keep import tooling isolated from
   runtime code. Coordinate any workspace changes with **2**.
2. Launch **2** against the accepted schema. Keep the existing SQLite
   verification commands usable by the transfer tool. Supply a buildable
   handoff or a focused test command that can run during the transition.
3. Launch **3**, **4** and **5** in parallel on the same storage handoff.
   Use the migrated disposable database for query checks. Report shared
   wiring changes to **2**. Leave workspace metadata generation to **6**.
4. Launch **6** on the combined branch. Include composition and cross-module
   test fixes, reconcile outstanding integration issues and return the evidence
   to the release operator. Deployment is a separate action.

### 1. Schema and transfer owner

- [ ] Keep versions 1–23 immutable. Add a PostgreSQL baseline under
  `migrations/postgres/`. Preserve keys, constraints, partial indexes, cascades,
  job completion trigger, purge counter, encrypted bytes and integer units.
- [ ] Build a Rust importer using SQLx. Restore into a private disposable copy,
  validate source checksums and apply pending SQLite migrations there. Check
  the v11 user and character backfill, v15 coverage and v18 catalog invalidation.
  Retain the upgraded copy so retries reuse generated workspace IDs.
- [ ] Reject unknown versions and populated targets. Load parents before children
  in one transaction. Reconcile seeded singleton rows. Verify every table by
  key and value, including nulls and blobs. Preserve SQLite sequence high-water
  marks even when the highest row was deleted. Never copy SQLx bookkeeping.
- [ ] Test empty, v10 and v23 inputs, failed import, retry, tampered migrations,
  ownership, restored sequences and completion guards. Publish schema and type
  mapping to assignments 2–5 before repository conversion.

### 2. Storage and build owner

- [ ] Own workspace manifests, lockfile, platform-storage, configuration,
  composition root and shared test setup. Replace the runtime SQLite pool with
  PostgreSQL, redact connection errors and credentials, set bounded timeouts
  and expose pool and lock metrics. Retain SQLite only for migration tools.
- [ ] Supply isolated databases for parallel tests. Publish the connection,
  transaction and fixture interfaces before assignments 3–5 integrate.
- [ ] Port outbox, due jobs, scheduler, retention, monitoring and execution
  guards. Race two claimants and test rollback, redelivery and Redis rebuild.
  Verify readiness against the expected migration history.

### 3. Accounts, grants and contracts owner

- [ ] Own these three modules and their integration tests. Port workspace
  ownership, grants, purge ordering, obligations and reminders. Test disconnect
  during refresh, competing reminder claims, duplicate sync, cross-workspace
  access, deletion racing writes and ciphertext round trips.

### 4. Market owner

- [ ] Own market-data and market-alerts plus their integration tests. Port
  catalog import, search, shared demand, order depth, history, alerts and
  delivery attempts. Verify case matching, aggregate types, price precision,
  simultaneous threshold crossings, retry recovery and permanent failures.

### 5. Inventory and logistics owner

- [ ] Own inventory, logistics and stock and transport integration tests. Lock
  stable owner rows before availability reads. Test last-unit contention,
  cancellation, partial delivery, duplicate web and Discord actions, concurrent
  sync, pending releases and account erasure.

### 6. Operations and integration owner

- [ ] Own Compose, Dockerfile, CI, backup scripts and operational docs. Use a
  private database service and persistent volume. Provide restricted backups,
  fresh-target restoration, readiness, smoke tests and failure recovery.
- [ ] After 1–5 merge, generate one workspace SQLx offline metadata set.
  Validate it against a freshly migrated database in CI. Check literal queries
  at compile time and inventory dynamic exceptions with integration coverage.
  Run formatting, strict Clippy, workspace tests with Redis and PostgreSQL,
  offline locked release build, docs check and Compose smoke. Verify backup
  restore, concurrent claims and Redis recovery before releasing.

## Cutover and rollback · release operator only

1. Confirm the verified online backup and matching restricted host copy. Preserve
   the current image digest, configuration and grant key separately. Verify a
   protected off-host copy before switching. Never rotate existing backups here.
2. Pause ingress, sends and workers. Stop all writers. Take a final WAL-safe
   snapshot using the old binary and verify a restore to a fresh path. Compare
   checksum and migration history. Keep the original volume untouched.
3. Run assignment 1 against the final snapshot and an isolated empty target.
   Block activation on any mismatch. Take a PostgreSQL dump and verify a restore
   into a separate database. Check sequence allocation, ownership, outstanding
   work and delivery state without external effects.
4. Configure the new service and a fresh Redis namespace. Check readiness and
   recovery before enabling traffic and sends. Monitor queue age, duplicate
   claims, lock waits and failures. Record evidence without personal data.
5. On failure before writes resume, stop the candidate and restart the old
   image against the frozen source with a fresh Redis namespace. After any new
   writes, stop both paths, preserve both stores and reconcile the delta and
   accepted sends before reverting. Never roll back by dropping new records.
