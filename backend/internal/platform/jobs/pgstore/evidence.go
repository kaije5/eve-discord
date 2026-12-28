package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	outboxCounts = pg.Static("jobs.evidence.outbox_counts",
		`SELECT status, queue, count(*), COALESCE(MIN(created_at), 0)
FROM outbox GROUP BY status, queue ORDER BY status, queue`)
	executionCounts = pg.Static("jobs.evidence.execution_counts",
		`SELECT status, job_type, count(*) FROM job_executions GROUP BY status, job_type ORDER BY status, job_type`)
)

// Evidence reads the counts of the durable job state for the operator's work report.
type Evidence struct {
	db    DB
	sched *Schedules
}

// EvidenceDB is what the report needs; *pg.Pool satisfies it.
type EvidenceDB interface {
	DB
	SchedDB
}

// NewEvidence returns the reader over db (a *pg.Pool).
func NewEvidence(db EvidenceDB) *Evidence { return &Evidence{db: db, sched: NewSchedules(db)} }

// OutboxCounts counts outbox rows by status and queue.
func (e *Evidence) OutboxCounts(ctx context.Context) ([]jobs.OutboxCount, error) {
	rs, err := e.db.Query(ctx, outboxCounts)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []jobs.OutboxCount{}
	for rs.Next() {
		var c jobs.OutboxCount
		if err := rs.Scan(&c.Status, &c.Queue, &c.Count, &c.OldestCreatedAt); err != nil {
			return nil, err
		}
		if q, ok := jobs.QueueBySuffix(c.Queue); ok {
			c.Queue = string(q) // the stored form is the stream suffix; the report uses the queue's name
		}
		out = append(out, c)
	}
	return out, rs.Err()
}

// ExecutionCounts counts job attempts by status and job type.
func (e *Evidence) ExecutionCounts(ctx context.Context) ([]jobs.ExecutionCount, error) {
	rs, err := e.db.Query(ctx, executionCounts)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []jobs.ExecutionCount{}
	for rs.Next() {
		var c jobs.ExecutionCount
		if err := rs.Scan(&c.Status, &c.JobType, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rs.Err()
}

// EnabledSchedules counts the schedules that will fire.
func (e *Evidence) EnabledSchedules(ctx context.Context) (int64, error) {
	return e.sched.CountEnabled(ctx)
}
