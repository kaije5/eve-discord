# ADR 0042: The Go job engine and its recovery guarantees

## Status
Accepted 2026-12-28 for G02.5 and G02.6 of the [Go migration plan](../superpowers/plans/2026-12-28-go-migration.md). Builds on [ADR 0040](0040-go-backend-migration.md) and the transaction and outbox amendment of [ADR 0033](0033-postgresql-and-checked-sql.md). The Rust worker design (`docs/architecture/worker-architecture.md`) stays the behavioral reference; this ADR records only where the Go engine states a rule more tightly than Rust did, or chose a form Rust did not have.

## Context
The Go backend needs the job system before any module can be ported: typed versioned jobs, a scheduler, an outbox dispatcher, Redis Streams consumers, leases, retry classes, dead letters and metrics, with the same on-disk state (outbox, `job_executions`, `job_completion_guards`, `scheduled_jobs`) so a Rust and a Go process can follow each other. The migration plan asks that a killed worker, a lost acknowledgement, an expired lease, a wiped Redis and a restored database all recover without repeating a completed effect. Three Rust behaviors were implicit and are written down here because a port that guesses them would differ in exactly the failure cases that matter.

## Decision
**Consumer-defined ports.** `internal/platform/jobs` declares the narrow interfaces the engine needs (`Outbox`, `Executions`, `Schedules`, `Transport`, `Leaser`, `EvidenceStore`, `QueueProbe`). `jobs/pgstore` implements the PostgreSQL ones and `jobs/redisq` the Redis ones. The engine imports neither, so a test substitutes one fault at a time and a module imports only `jobs`.

**Order of effects.** A result is stored in PostgreSQL before the message is acknowledged. A retry is written to the delayed set, then recorded, then acknowledged; a dead letter is recorded, then copied to the dead-letter stream and acknowledged in one script, so a failed copy leaves the message pending. A crash between any two steps redelivers the message and the idempotency guard (a partial unique index on succeeded executions, kept after retention by `job_completion_guards`) turns a repeat into a recorded skip.

**Leases guard against two runs of one key.** A handler holds `job:{idempotency key}` while it runs and renews it every third of its lifetime. When the deadline passes, the lease is lost or shutdown cancels the job, the supervisor cancels the handler and waits for it (up to `StopGrace`) before it records a retry. A handler that still has not returned keeps its lease until it expires and is counted (`job_incidents_total{cause="handler_not_stopped"}`), so its key cannot start a second time while it may still be running. Rust aborted the task, where a Go goroutine cannot be aborted, and then released the lease.

**No sleeping.** A retry is a persisted delayed entry promoted by the polling loop. The loops wait through an injected `Pacer`, handler deadlines and heartbeats through an injected `Timer`, and time through `clock.Clock`; no test sleeps for time to pass, and a stopped process loses no retry because the outbox repairs the delayed set after a Redis loss.

**Recorded attempts are not run again.** Before a delivery runs, the supervisor reads the stored status of its attempt. A retry was stored before the delayed entry was acknowledged, so a redelivered old message is only acknowledged; a dead letter whose copy failed is copied again (reason `recorded_dead_letter`) and acknowledged; neither reaches the handler. A message the engine rejects (unknown type, unsupported version, redelivery limit) is recorded before it leaves the stream, like a handler failure. Rust reopened such attempts.

**Shutdown.** When the shutdown grace ends the supervisor stops waiting for a handler's own deadline and takes the same bounded stop path as a timeout, so shutdown ends within the grace plus `StopGrace`. Each pass starts at a different queue, so a busy queue cannot keep the others unread.

**Redelivery limit.** A message delivered more than twice its attempt limit is dead-lettered as `redelivery_limit` without running. Deliveries that only waited for a free slot in the same process do not count toward it.

**Error text.** Only a classified fault carries a message that may be stored or logged. Any other error, and every panic value, is replaced by a fixed sentence, because handlers wrap upstream bodies and identifiers.

**Redis loss.** An epoch marker in Redis tells the dispatcher that Redis was lost or is new. It then marks every published row whose job has not reached a final state as pending again (a waiting retry keeps its due time and its next attempt number). The durable execution record, not a retention window, decides what is unfinished. After a database restore the operator uses a fresh key namespace, which has the same effect.

**Work evidence.** `/metrics` carries the Rust series (`jobs_queued_total`, `jobs_completed_total`, `jobs_failed_total`, `jobs_duplicate_total`, `job_duration_seconds`, `workers_active`, `outbox_pending`) plus `job_incidents_total`, `outbox_dispatch_total` and `scheduled_jobs_fired_total`. `companion work-report` prints outbox, execution, schedule and queue counts as JSON from PostgreSQL and, if reachable, Redis. It changes nothing, applies no migration and never prints keys, payloads, namespaces or connection errors.

## Alternatives
- **A goroutine per job type or per user with sleeping backoff.** Simple, but loses a retry when the process stops and grows with the user count. Rejected by the worker rules in `AGENTS.md`.
- **Release the lease when a handler ignores cancellation.** Keeps the worker moving, but lets the retry overlap the handler that is still running. The kept lease costs at most one lease lifetime of delay for that key.
- **Exactly-once through a transaction that spans PostgreSQL and Redis.** Not possible; the guard plus at-least-once delivery gives the same visible result for effects that use the idempotency key.
- **Reuse the outbox after Redis loss only through retention windows.** A window drops work older than itself; the execution record does not.

## Trade-offs
A handler whose result was not stored may run its effect again, so every handler must make its own effect idempotent by the key (the effect ledger in `recovery_test.go` shows exactly one repeat in that case and none after a stored result). Keeping a leaked handler's lease delays that key for up to `REDIS__LEASE_TTL_SECS`. The report reads PostgreSQL with group-by scans, which is cheap at this size and not meant to be polled every second.

## Consequences
Later modules register `jobs.Registration` values with `app.Options.Jobs`, write events with `pgstore.Enqueue` inside their own transaction, and get retry, dead lettering, leases, metrics and recovery without writing any of it. A change to the order of effects, the lease rule or the recovery path fails a named test in `internal/platform/jobs` (`supervisor_test.go`, `dispatcher_test.go`, `recovery_test.go`).

## Reconsider when
Revisit the kept lease if a handler type needs to be killed hard (a subprocess), the redelivery limit if a legitimate job needs more than twice its attempts, and the report if an operator needs history rather than a snapshot, which is when it moves to metrics storage.
