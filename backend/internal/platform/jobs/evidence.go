package jobs

import (
	"context"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// OutboxCount is how many outbox rows are in one status for one queue, and when the oldest was
// written.
type OutboxCount struct {
	Status          string `json:"status"`
	Queue           string `json:"queue"`
	Count           int64  `json:"count"`
	OldestCreatedAt int64  `json:"oldest_created_at"`
}

// ExecutionCount is how many job attempts are in one status for one job type.
type ExecutionCount struct {
	Status  string `json:"status"`
	JobType string `json:"job_type"`
	Count   int64  `json:"count"`
}

// QueueEvidence is what Redis holds. Available is false when Redis could not be read; nothing of
// the failure is kept, because the connection error may name an address or a credential.
type QueueEvidence struct {
	Available   bool             `json:"available"`
	Depth       map[string]int64 `json:"depth"`
	DeadLetters int64            `json:"dead_letters"`
	Delayed     int64            `json:"delayed"`
}

// WorkEvidence is the operator's view of the job system: what is waiting, running, finished and
// failed, from the durable record and from the queues. It holds counts and names only, never a
// payload, identifier or key.
type WorkEvidence struct {
	At               int64            `json:"at"`
	Outbox           []OutboxCount    `json:"outbox"`
	Executions       []ExecutionCount `json:"executions"`
	EnabledSchedules int64            `json:"enabled_schedules"`
	Queues           QueueEvidence    `json:"queues"`
}

// EvidenceStore is the durable side of the report (PostgreSQL).
type EvidenceStore interface {
	OutboxCounts(ctx context.Context) ([]OutboxCount, error)
	ExecutionCounts(ctx context.Context) ([]ExecutionCount, error)
	EnabledSchedules(ctx context.Context) (int64, error)
}

// QueueProbe is the queue side of the report (Redis).
type QueueProbe interface {
	Depth(ctx context.Context, q Queue) (int64, error)
	DeadLetters(ctx context.Context) (int64, error)
	Delayed(ctx context.Context) (int64, error)
}

// Collect reads the durable counts, which must succeed, and the queue counts, which may not: the
// report is most wanted when Redis is the problem. A nil probe means queues were not asked for.
func Collect(ctx context.Context, store EvidenceStore, probe QueueProbe, now clock.Millis) (WorkEvidence, error) {
	ev := WorkEvidence{At: int64(now), Outbox: []OutboxCount{}, Executions: []ExecutionCount{}, Queues: QueueEvidence{Depth: map[string]int64{}}}
	var err error
	if ev.Outbox, err = store.OutboxCounts(ctx); err != nil {
		return WorkEvidence{}, fmt.Errorf("outbox counts: %w", err)
	}
	if ev.Executions, err = store.ExecutionCounts(ctx); err != nil {
		return WorkEvidence{}, fmt.Errorf("execution counts: %w", err)
	}
	if ev.EnabledSchedules, err = store.EnabledSchedules(ctx); err != nil {
		return WorkEvidence{}, fmt.Errorf("schedule count: %w", err)
	}
	if ev.Outbox == nil {
		ev.Outbox = []OutboxCount{}
	}
	if ev.Executions == nil {
		ev.Executions = []ExecutionCount{}
	}
	if probe != nil {
		ev.Queues = readQueues(ctx, probe)
	}
	return ev, nil
}

func readQueues(ctx context.Context, probe QueueProbe) QueueEvidence {
	q := QueueEvidence{Depth: map[string]int64{}}
	for _, name := range AllQueues {
		n, err := probe.Depth(ctx, name)
		if err != nil {
			return QueueEvidence{Depth: map[string]int64{}}
		}
		q.Depth[string(name)] = n
	}
	var err error
	if q.DeadLetters, err = probe.DeadLetters(ctx); err != nil {
		return QueueEvidence{Depth: map[string]int64{}}
	}
	if q.Delayed, err = probe.Delayed(ctx); err != nil {
		return QueueEvidence{Depth: map[string]int64{}}
	}
	q.Available = true
	return q
}
