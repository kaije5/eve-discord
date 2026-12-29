// Package cutover is the one-way switch from the Rust backend's database to the Go backend
// (plan G06.5 and G07, ADR 0040). It runs against a restored copy, never the live database, and
// does four things in order: it refuses a wrong target, retires every pending effect of the
// Rust era in a recorded way, resets credentials to "needs fresh consent", and only then writes
// the completion marker the Go services require before they start.
//
// Everything it owns lives in its own PostgreSQL schema, `cutover`, outside the shared migration
// history, so the Rust build and the checked history stay as they are. The ledger holds one run
// row, one marker row, a log of finished phases and an archive of everything it retired.
//
// Rules the code keeps:
//   - dry-run is the default and writes nothing, not even the ledger;
//   - each phase is one transaction that also logs itself, so a crash leaves a whole phase or none;
//   - rows are retired only up to the high-water marks recorded at the fence; anything newer is
//     never touched, and an unfinished run that finds newer work refuses instead of continuing;
//   - retired work is archived and removed from the tables dispatchers read. It is never marked
//     as executed, and an unconfirmed send is never made again.
package cutover

// ddl creates the ledger. It is idempotent and runs inside the first phase's transaction.
const ddl = `
CREATE SCHEMA IF NOT EXISTS cutover;
CREATE TABLE IF NOT EXISTS cutover.run (
    singleton        BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    run_id           TEXT    NOT NULL,
    database_name    TEXT    NOT NULL,
    legacy_namespace TEXT    NOT NULL,
    redis_namespace  TEXT    NOT NULL,
    boundary_ms      BIGINT  NOT NULL,
    outbox_hwm       BIGINT,
    event_hwm        BIGINT,
    before_counts    TEXT,
    started_ms       BIGINT  NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.phase_log (
    phase   TEXT PRIMARY KEY,
    seq     BIGINT GENERATED ALWAYS AS IDENTITY,
    done_ms BIGINT NOT NULL,
    detail  TEXT   NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.marker (
    singleton       BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    run_id          TEXT   NOT NULL,
    completed_ms    BIGINT NOT NULL,
    redis_namespace TEXT   NOT NULL,
    summary         TEXT   NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.retired_outbox (
    id              BIGINT PRIMARY KEY,
    event_id        TEXT   NOT NULL,
    event_type      TEXT   NOT NULL,
    queue           TEXT   NOT NULL,
    envelope        TEXT   NOT NULL,
    idempotency_key TEXT   NOT NULL,
    status          TEXT   NOT NULL,
    attempts        BIGINT NOT NULL,
    available_at    BIGINT NOT NULL,
    created_at      BIGINT NOT NULL,
    published_at    BIGINT,
    last_error      TEXT,
    class           TEXT   NOT NULL,
    retired_ms      BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.retired_notification (
    event_id          BIGINT PRIMARY KEY,
    previous_state    TEXT   NOT NULL,
    previous_attempts BIGINT NOT NULL,
    previous_error    TEXT,
    class             TEXT   NOT NULL,
    retired_ms        BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.retired_execution (
    job_id          TEXT   NOT NULL,
    attempt         BIGINT NOT NULL,
    job_type        TEXT   NOT NULL,
    idempotency_key TEXT   NOT NULL,
    previous_status TEXT   NOT NULL,
    class           TEXT   NOT NULL,
    retired_ms      BIGINT NOT NULL,
    PRIMARY KEY (job_id, attempt)
);
CREATE TABLE IF NOT EXISTS cutover.retired_schedule (
    schedule_key TEXT PRIMARY KEY,
    action       TEXT   NOT NULL,
    previous     TEXT   NOT NULL,
    retired_ms   BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS cutover.reset_grant (
    grant_id            TEXT PRIMARY KEY,
    previous_status     TEXT   NOT NULL,
    previous_generation BIGINT NOT NULL,
    reset_ms            BIGINT NOT NULL
);
`

// Phase is one transaction of the cutover. Phases run in the order of Phases.
type Phase string

const (
	// PhasePrepare creates the ledger and records the run, its clock boundary and its namespaces.
	PhasePrepare Phase = "prepare"
	// PhaseFence locks the writers' tables, records the high-water marks and the counts before.
	PhaseFence Phase = "fence"
	// PhaseGrants invalidates every legacy grant generation and marks it for fresh consent.
	PhaseGrants Phase = "grants"
	// PhaseSchedules removes grant schedules, retires one-shots and starts the rest at the boundary.
	PhaseSchedules Phase = "schedules"
	// PhaseOutbox archives and removes unfinished Rust-era outbox rows.
	PhaseOutbox Phase = "outbox"
	// PhaseNotifications cancels unsent notifications and settles uncertain ones as failed.
	PhaseNotifications Phase = "notifications"
	// PhaseExecutions closes attempts the Rust process left running.
	PhaseExecutions Phase = "executions"
	// PhaseVerify proves the end state against the counts taken at the fence.
	PhaseVerify Phase = "verify"
	// PhaseComplete writes the completion marker. It is the last write and the only one the Go
	// services wait for.
	PhaseComplete Phase = "complete"
)

// Phases is the order a run takes.
var Phases = []Phase{PhasePrepare, PhaseFence, PhaseGrants, PhaseSchedules, PhaseOutbox, PhaseNotifications, PhaseExecutions, PhaseVerify, PhaseComplete}

// retiredCategory is the error category of an attempt the cutover closed. It is not a success,
// and it is not the "Abandoned" category the job recovery path republishes.
const retiredCategory = "CutoverRetired"
