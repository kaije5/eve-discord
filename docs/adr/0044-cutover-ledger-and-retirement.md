# ADR 0044: Cutover ledger and retirement of Rust-era effects

## Status
Proposed 2026-12-29 with the G06.5 tool (`backend/cmd/cutover`, `backend/internal/platform/cutover`). Implements the "Data disposition" and "Two required schema checks" of the [Go migration plan](../superpowers/plans/2026-12-28-go-migration.md#g07--switch-production-once) under [ADR 0040](0040-go-backend-migration.md). The tool is built and tested on synthetic data only. It has not been rehearsed on a restored copy of production data, and nothing has been cut over.

## Context
The plan needs a repeatable, interruptible switch that retires the Rust backend's pending effects without ever marking abandoned work as executed, never resends a message that may already have left, and lets no Go worker start on a half-finished reset. Two schema gaps were named: the outbox and notification status constraints have no general "retired" state, and `grants_grants.refresh_ciphertext` is mandatory. The shared migration history is also the contract with the Rust build, which embeds it, checks its checksums and pins table totals in CI.

## Decision
- **The tool owns a separate PostgreSQL schema, `cutover`, outside the shared migration history.** It creates it itself inside its first transaction. The Rust build, the migration manifest and the checked SQL do not change. The schema holds one run row, one marker row, a phase log and archive tables of everything retired.
- **Retirement removes rows from the tables that dispatchers read and archives them.** Unfinished outbox rows go to `cutover.retired_outbox` with a class, and are deleted from `outbox`. Every claim, publish, recovery and count then ignores them with no change to any dispatcher, and nothing is marked `published` or `succeeded`. Status constraints stay as they are. Completion keys (`job_completion_guards`, succeeded executions) and settled history stay, so a finished job is never run twice.
- **Notifications:** unsent ones become `cancelled`. A claim that was in flight (`sending`) becomes `failed` with `unconfirmed by cutover`, the state Go's own settle path uses, and is quarantined in the archive. Neither is ever sent. A notification in `blocking` (a recipient refusal whose account repair has not run) stops the apply: the Rust backend must finish it during the drain.
- **Attempts left `running`** are closed as `failed` with the category `CutoverRetired`, not `Abandoned` (which Go's recovery republishes) and never `succeeded`.
- **Credentials:** every grant becomes `needs_reauth`, its generation advances, its sync state is marked `reauth_required` and its schedules are removed. The sealed ciphertext is left alone: Go never opens a Rust-sealed grant, and the column cannot be emptied without a dummy value or a migration. Fresh consent overwrites it, and disconnect purges the row.
- **Schedules** of grant sync are removed, overdue one-shots are disabled, and overdue recurring schedules start at the cutover boundary. Each change is archived.
- **Durable obligations carry forward untouched:** reservations, trip holds, pending releases, pending purges and removals, reminders, snoozes and all business records. The verify phase compares row counts of every table with the counts taken at the fence.
- **Phases are single transactions that log themselves**, in the order prepare, fence, grants, schedules, outbox, notifications, executions, verify, complete. The completion marker is the last write. Retirement is bounded by high-water marks recorded at the fence. A run that finds newer work than its fence refuses and touches nothing. A completed database makes every later run a read-only report.
- **Start gate:** with `EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true` the Go server checks the marker, and that it names the configured Redis namespace, before it migrates or opens a connection pool. The fresh namespace is recorded in the marker and must be empty and different from the legacy one.
- **Dry run is the default** and writes nothing, not even the ledger. An apply needs the database name twice and refuses on any blocker: wrong database, a migration history that is not exactly the one this build ships, other sessions on the database, live legacy consumers in Redis, unclassified effects, pending block repairs and, unless accepted, uncertain sends.

## Alternatives
- **A forward migration adding a retired state and a reauthorisation state.** It states the model in SQL, but changes the Rust embed and its CI schema totals, would have to be honoured in every dispatcher and scanner, and would be hard to reverse. Reconsider if a retired state is wanted for later cutovers.
- **Mark retired outbox rows `failed`.** Simpler, but recovery and monitoring read `failed` as an error, and a later change to retry failed rows would resurrect them.
- **Delete without archive.** Loses the audit trail the plan requires.
- **A trigger fencing Rust writes.** Would add a hidden failure mode to a rollback. The runbook fences Rust by stopping it and disabling restart instead.
- **Empty the credential column or insert a placeholder.** Violates `NOT NULL` or the rule against dummy credentials.

## Trade-offs
The retired copies hold the envelopes of retired jobs (payloads may carry Discord or character identifiers), so the `cutover` schema has the retention of the database it lives in and must be dropped once the owner no longer needs the audit. The sealed Rust ciphertext stays in the database until reconsent or disconnect, protected by the Rust key as before. The tool classifies by job type with a fixed table; a new type fails a test and an apply until it gets a rule. Archive-and-delete is irreversible on the copy, so the rollback is the untouched original database.

## Consequences
New package `backend/internal/platform/cutover`, command `backend/cmd/cutover`, one Go-only configuration key, and a SQL-policy exception for the package (it is offline, runs once, and its SQL is tested against a real database). Operator steps are drafted in [backup and restore](../operations/backup-restore.md#cutover-to-the-go-backend-rehearsed-on-synthetic-data) and [release](../operations/release.md#go-cutover-window-rehearsed-on-synthetic-data) and were rehearsed twice on synthetic data in G06.6 (one abort, one switch; not yet on real data). That rehearsal found that the Go start did not finish carried character removals and grant purges, which the Rust backend did; the Go start now does (`identity.recover` in `backend/internal/app`).

## Reconsider when
A second cutover is needed, the owner wants the sealed Rust credentials removed rather than dormant, a job type is added or retired, or the retired archive must survive longer than the copy.
