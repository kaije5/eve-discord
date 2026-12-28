package pgstore

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const maxMessageLen = 500

// abandoned is the error category written on attempts closed because their worker died.
const abandoned = "Abandoned"

var (
	startExecution = pg.Static("jobs.executions.start",
		`INSERT INTO job_executions
(job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
VALUES ($1, $2, $3, $4, $5, 'running', $6)
ON CONFLICT (job_id, attempt) DO UPDATE SET status = 'running', started_at = excluded.started_at,
finished_at = NULL, error_category = NULL, error_message = NULL, retry_at = NULL
WHERE job_executions.status <> 'succeeded' AND job_executions.status <> 'running'`)
	finishExecution = pg.Static("jobs.executions.finish",
		`UPDATE job_executions SET status = $1, finished_at = $2, error_category = $3, error_message = $4,
retry_at = $5 WHERE job_id = $6 AND attempt = $7 AND status = 'running'`)
	abandonExecutions = pg.Static("jobs.executions.abandon_running",
		`UPDATE job_executions SET status = 'failed', finished_at = $1, error_category = $2,
error_message = 'worker stopped before the attempt finished'
WHERE status = 'running' AND started_at < $3`)
	hasSucceeded = pg.Static("jobs.executions.has_succeeded",
		`SELECT EXISTS(SELECT 1 FROM job_executions WHERE idempotency_key = $1 AND status = 'succeeded')
OR EXISTS(SELECT 1 FROM job_completion_guards WHERE idempotency_key = $1)`)
	executionStatus = pg.Static("jobs.executions.status",
		`SELECT status FROM job_executions WHERE job_id = $1 AND attempt = $2`)
	deleteFinished = pg.Static("jobs.executions.delete_finished",
		`DELETE FROM job_executions WHERE (job_id, attempt) IN (SELECT job_id, attempt
FROM job_executions WHERE finished_at IS NOT NULL AND finished_at < $1
AND status != 'succeeded' ORDER BY finished_at LIMIT $2 FOR UPDATE SKIP LOCKED)`)
)

// Executions is the durable record of job attempts. A partial unique index allows one succeeded
// row per idempotency key, which is the duplicate guard; the completion guards keep that fact
// after retention deletes the row.
type Executions struct{ db Execer }

// NewExecutions returns the execution log over db (a *pg.Pool).
func NewExecutions(db Execer) *Executions { return &Executions{db: db} }

// Start records the start of an attempt. The same (job, attempt) while running, or after it
// succeeded, changes nothing. Any other closed row is reopened: the same envelope and attempt
// run again after a Redis loss or a worker crash.
func (x *Executions) Start(ctx context.Context, env job.Envelope, now clock.Millis) error {
	_, err := x.db.Exec(ctx, startExecution, env.JobID, int64(env.Attempt), env.JobType, env.IdempotencyKey, env.CorrelationID, int64(now))
	return err
}

// Finish closes a running attempt with out. Only a running row changes, so a late redelivery never
// overwrites a final status. A second success for one idempotency key is jobs.ErrConflict.
func (x *Executions) Finish(ctx context.Context, jobID string, attempt uint32, out jobs.Outcome, now clock.Millis) error {
	var category, message any
	if out.Status != jobs.StatusSucceeded && out.Status != jobs.StatusSkippedDuplicate {
		category = out.Category
		message = truncate(out.Message)
	}
	var retryAt any
	if out.Status == jobs.StatusRetry {
		retryAt = int64(out.RetryAt)
	}
	_, err := x.db.Exec(ctx, finishExecution, string(out.Status), int64(now), category, message, retryAt, jobID, int64(attempt))
	if pg.Code(err) == "23505" {
		return errors.Join(jobs.ErrConflict, err)
	}
	return err
}

func truncate(s string) string {
	if r := []rune(s); len(r) > maxMessageLen {
		return string(r[:maxMessageLen])
	}
	return s
}

// AbandonRunningBefore closes attempts that started before cutoff and are still running: their
// worker died without finishing. Call it at start, when no job of this process can be running yet.
func (x *Executions) AbandonRunningBefore(ctx context.Context, cutoff, now clock.Millis) (int64, error) {
	return x.db.Exec(ctx, abandonExecutions, int64(now), abandoned, int64(cutoff))
}

// HasSucceeded reports whether the key succeeded, including after retention removed the row.
func (x *Executions) HasSucceeded(ctx context.Context, key string) (bool, error) {
	var ok bool
	if err := x.db.QueryRow(ctx, hasSucceeded, key).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

// DeleteFinishedBefore removes up to batch finished attempts older than cutoff. Running attempts
// and successes stay: successes are what idempotency needs.
func (x *Executions) DeleteFinishedBefore(ctx context.Context, cutoff clock.Millis, batch int) (int64, error) {
	return x.db.Exec(ctx, deleteFinished, int64(cutoff), int64(batch))
}

// Status is the recorded status of one attempt, or "" when it was never recorded. The supervisor
// reads it before it runs a delivery: an attempt that already ended in a retry or a dead letter
// is finished from its record, never run again.
func (x *Executions) Status(ctx context.Context, jobID string, attempt uint32) (string, error) {
	var status string
	switch err := x.db.QueryRow(ctx, executionStatus, jobID, int64(attempt)).Scan(&status); {
	case errors.Is(err, pg.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	}
	return status, nil
}
