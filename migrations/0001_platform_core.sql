-- Platform tables: outbox, job execution records and persisted schedules (Phase 2).
-- Timestamps are UTC unix milliseconds.

CREATE TABLE outbox (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id        TEXT    NOT NULL UNIQUE,
    event_type      TEXT    NOT NULL,
    queue           TEXT    NOT NULL,
    envelope        TEXT    NOT NULL,
    idempotency_key TEXT    NOT NULL,
    status          TEXT    NOT NULL CHECK (status IN ('pending', 'published', 'failed')),
    attempts        INTEGER NOT NULL DEFAULT 0,
    available_at    INTEGER NOT NULL,
    created_at      INTEGER NOT NULL,
    published_at    INTEGER,
    last_error      TEXT
);
CREATE INDEX ix_outbox_status_available ON outbox (status, available_at);
CREATE INDEX ix_outbox_idempotency_key ON outbox (idempotency_key);

CREATE TABLE job_executions (
    job_id          TEXT    NOT NULL,
    attempt         INTEGER NOT NULL,
    job_type        TEXT    NOT NULL,
    idempotency_key TEXT    NOT NULL,
    correlation_id  TEXT    NOT NULL,
    status          TEXT    NOT NULL CHECK (status IN
        ('running', 'succeeded', 'retry', 'failed', 'dead_lettered', 'skipped_duplicate')),
    started_at      INTEGER NOT NULL,
    finished_at     INTEGER,
    error_category  TEXT,
    error_message   TEXT,
    PRIMARY KEY (job_id, attempt)
);
-- At most one success per idempotency key: the durable duplicate guard.
CREATE UNIQUE INDEX ux_job_executions_success
    ON job_executions (idempotency_key) WHERE status = 'succeeded';
CREATE INDEX ix_job_executions_finished ON job_executions (finished_at);

CREATE TABLE scheduled_jobs (
    schedule_key   TEXT    PRIMARY KEY,
    queue          TEXT    NOT NULL,
    job_type       TEXT    NOT NULL,
    schema_version INTEGER NOT NULL,
    payload        TEXT    NOT NULL,
    interval_ms    INTEGER CHECK (interval_ms IS NULL OR interval_ms > 0),
    next_run_at    INTEGER NOT NULL,
    enabled        INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    updated_at     INTEGER NOT NULL
);
CREATE INDEX ix_scheduled_jobs_due ON scheduled_jobs (enabled, next_run_at);
