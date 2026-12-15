-- Recovery and retention also look up retries, failures and dead letters.
CREATE INDEX ix_job_executions_key_status_attempt
    ON job_executions (idempotency_key, status, attempt DESC);

-- Redis can redeliver an unacknowledged message indefinitely. Preserve only the
-- key when removing success details, atomically for both outbox and orphan jobs.
CREATE TABLE job_completion_guards (
    idempotency_key TEXT PRIMARY KEY
) WITHOUT ROWID;

CREATE TRIGGER preserve_job_success BEFORE DELETE ON job_executions
WHEN OLD.status = 'succeeded'
BEGIN
    INSERT OR IGNORE INTO job_completion_guards (idempotency_key) VALUES (OLD.idempotency_key);
END;
