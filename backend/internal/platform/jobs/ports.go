package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

// The interfaces below are what the engine needs from its stores. They are declared here, by the
// consumer, and each adapter (jobs/pgstore for PostgreSQL, jobs/redisq for Redis) implements only
// what it can. Tests drive the engine with the real adapters on disposable servers, and with small
// fakes where a failure cannot be provoked otherwise.

// OutboxRow is a claimed outbox row.
type OutboxRow struct {
	ID             int64
	EventType      string
	Queue          Queue
	Envelope       job.Envelope
	IdempotencyKey string
	Attempts       uint32
	// LeaseUntil is the end of this claim's lease. The Claimed operations change a row only while
	// it still carries this value, so a claimant whose lease ran out cannot touch a row that
	// another claimant now holds.
	LeaseUntil clock.Millis
}

// Outbox is the dispatcher's view of the transactional outbox.
type Outbox interface {
	Claim(ctx context.Context, now clock.Millis, limit int, queues []Queue) ([]OutboxRow, error)
	MarkPublishedClaimed(ctx context.Context, r OutboxRow, now clock.Millis) error
	MarkAttemptFailedClaimed(ctx context.Context, id int64, leaseUntil, retryAt clock.Millis, msg string, maxAttempts int) error
	ReleaseClaimed(ctx context.Context, r OutboxRow, now clock.Millis) error
	RecoverUnfinished(ctx context.Context, batch int) (int64, error)
}

// Delivery is one message handed to a consumer.
type Delivery struct {
	EntryID string
	Queue   Queue
	Raw     string
	// DeliveryCount is how many times the stream has delivered the entry, read from its pending
	// list, not from the payload.
	DeliveryCount int64
}

// Reclaimed is a page of taken-over deliveries and where the next page starts.
type Reclaimed struct {
	Deliveries []Delivery
	// NextCursor goes to the next call; "0-0" means the scan reached the end and starts over.
	NextCursor string
}

// ErrNoGroup means the stream or its consumer group is gone: the queue server lost its data.
var ErrNoGroup = errors.New("jobs: the consumer group is missing")

// Transport is the queue server: streams with one consumer group, delayed retries, a dead-letter
// stream and the marker that tells a lost server from a new one.
type Transport interface {
	// EnsureGroups creates the stream and consumer group of every queue; safe to repeat.
	EnsureGroups(ctx context.Context) error
	// Depth is the number of outstanding entries (undelivered plus pending).
	Depth(ctx context.Context, q Queue) (int64, error)
	Publish(ctx context.Context, q Queue, env job.Envelope) error
	Read(ctx context.Context, q Queue, consumer string, count int) ([]Delivery, error)
	Reclaim(ctx context.Context, q Queue, consumer string, minIdle time.Duration, cursor string, count int) (Reclaimed, error)
	// Ack acknowledges and deletes the entry.
	Ack(ctx context.Context, d Delivery) error
	// DeadLetter copies the entry to the dead-letter stream with a reason and acknowledges it, as
	// one step: if the copy fails the entry stays pending.
	DeadLetter(ctx context.Context, d Delivery, reason string, maxLen int64) error
	// Delay stores a retry until due; PromoteDue moves due retries into their streams.
	Delay(ctx context.Context, q Queue, env job.Envelope, due clock.Millis) error
	PromoteDue(ctx context.Context, now clock.Millis, limit int) (int, error)
	// Epoch reports whether the marker exists; MarkEpoch creates it if absent.
	Epoch(ctx context.Context) (bool, error)
	MarkEpoch(ctx context.Context) error
}

// Lease is a held, ownership-checked lease.
type Lease interface {
	// Renew extends the lease; false means it is no longer ours.
	Renew(ctx context.Context, ttl time.Duration) (bool, error)
	// Release frees it; false means it was already gone or owned by someone else.
	Release(ctx context.Context) (bool, error)
}

// Leaser takes leases by name. Acquire reports false when someone else holds it.
type Leaser interface {
	Acquire(ctx context.Context, name string, ttl time.Duration) (Lease, bool, error)
}

// Status is how an attempt ended, as stored in job_executions.
type Status string

const (
	StatusSucceeded        Status = "succeeded"
	StatusRetry            Status = "retry"
	StatusFailed           Status = "failed"
	StatusDeadLettered     Status = "dead_lettered"
	StatusSkippedDuplicate Status = "skipped_duplicate"
)

// Outcome is the result recorded for an attempt.
type Outcome struct {
	Status   Status
	Category string
	Message  string
	RetryAt  clock.Millis // Status == StatusRetry only
}

// ErrConflict means a second success was recorded for an idempotency key.
var ErrConflict = errors.New("jobs: the idempotency key already succeeded")

// Executions is the durable record of attempts. It is the idempotency guard: a key that succeeded
// is never run again, and the record outlives retention (the completion guards).
type Executions interface {
	// Start records an attempt as running. The same (job, attempt) while running or after it
	// succeeded changes nothing; any other closed row is reopened.
	Start(ctx context.Context, env job.Envelope, now clock.Millis) error
	// Finish closes a running attempt. Only a running row changes. ErrConflict reports a second
	// success for one key.
	Finish(ctx context.Context, jobID string, attempt uint32, out Outcome, now clock.Millis) error
	HasSucceeded(ctx context.Context, key string) (bool, error)
	// Status is the recorded status of one attempt, or "" when it was never recorded.
	Status(ctx context.Context, jobID string, attempt uint32) (string, error)
	// AbandonRunningBefore closes attempts left running by a dead worker, started before cutoff.
	AbandonRunningBefore(ctx context.Context, cutoff, now clock.Millis) (int64, error)
}

// ScheduledJob is a stored schedule row.
type ScheduledJob struct {
	Key           string
	Queue         Queue
	JobType       string
	SchemaVersion uint16
	Payload       json.RawMessage
	Interval      time.Duration // zero runs once
	NextRunAt     clock.Millis
}

// Fire is the decision for one due schedule: the job to enqueue and the next run time. A zero
// Next removes a one-shot schedule.
type Fire struct {
	Envelope job.Envelope
	Next     clock.Millis
}

// Schedules reads due schedules and fires them atomically.
type Schedules interface {
	// Due returns enabled schedules due at now for the given queues, oldest first. A schedule
	// that cannot be decoded is disabled so it does not block the others.
	Due(ctx context.Context, now clock.Millis, limit int, queues []Queue) ([]ScheduledJob, error)
	// FireDue runs, in one transaction: for each planned schedule, re-read it (locking it), skip
	// it if it changed since planning, enqueue the job from plan and advance or remove the
	// schedule. It returns how many were fired. plan must be pure: the transaction may be retried.
	FireDue(ctx context.Context, now clock.Millis, planned []ScheduledJob, plan func(ScheduledJob) Fire) (int, error)
}
