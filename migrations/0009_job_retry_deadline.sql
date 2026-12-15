-- Phase 7: remember when a retried attempt is due, so recovery after a Redis loss can keep the
-- deadline (and not run the retry early). Timestamps are UTC unix milliseconds.
ALTER TABLE job_executions ADD COLUMN retry_at INTEGER;
