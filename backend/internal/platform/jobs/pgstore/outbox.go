// Package pgstore keeps the job system's state in PostgreSQL: the transactional outbox, the
// execution log with its completion guards, and the schedules. It is the PostgreSQL adapter of the
// interfaces the jobs engine declares; nothing here knows Redis.
package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// ClaimLease is how long a claimed outbox row stays invisible to other claimants.
const ClaimLease = 60 * time.Second

const maxErrorLen = 500

// Execer is what Enqueue needs. Both *pg.Pool and *pg.Tx satisfy it, so an event is written in the
// caller's transaction (the normal case: the business write and the event commit together) or on
// its own.
type Execer interface {
	Exec(ctx context.Context, st pg.Stmt, args ...any) (int64, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

// DB is what the outbox's own operations need; *pg.Pool satisfies it.
type DB interface {
	Execer
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
}

var (
	insertOutbox = pg.Static("jobs.outbox.insert",
		`INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, $2, $3, $4, $5, 'pending', $6, $7) ON CONFLICT (queue, idempotency_key) DO NOTHING`)
	outboxIDByKey = pg.Static("jobs.outbox.id_by_key", `SELECT id FROM outbox WHERE queue = $1 AND idempotency_key = $2`)
	claimOutbox   = pg.Static("jobs.outbox.claim",
		`UPDATE outbox SET available_at = $4 WHERE id IN (
SELECT id FROM outbox WHERE status = 'pending' AND available_at <= $1
AND queue = ANY($2) ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED)
RETURNING id, event_type, queue, envelope, idempotency_key, attempts, available_at`)
	releaseOutbox        = pg.Static("jobs.outbox.release", `UPDATE outbox SET available_at = $1 WHERE id = $2 AND status = 'pending'`)
	releaseClaimedOutbox = pg.Static("jobs.outbox.release_claimed",
		`UPDATE outbox SET available_at = $1 WHERE id = $2 AND status = 'pending' AND available_at = $3`)
	markPublished = pg.Static("jobs.outbox.mark_published",
		`UPDATE outbox SET status = 'published', published_at = $1, last_error = NULL,
available_at = LEAST(available_at, $1) WHERE id = $2`)
	markPublishedClaimed = pg.Static("jobs.outbox.mark_published_claimed",
		`UPDATE outbox SET status = 'published', published_at = $1, last_error = NULL,
available_at = LEAST(available_at, $1)
WHERE id = $2 AND status = 'pending' AND available_at = $3`)
	markFailed = pg.Static("jobs.outbox.mark_failed",
		`UPDATE outbox SET attempts = attempts + 1, available_at = $1, last_error = $2,
status = CASE WHEN attempts + 1 >= $3 THEN 'failed' ELSE 'pending' END
WHERE id = $4 AND ($5::bigint IS NULL OR (status = 'pending' AND available_at = $5))`)
	recoverOutbox = pg.Static("jobs.outbox.recover_unfinished",
		`UPDATE outbox SET status = 'pending', published_at = NULL,
available_at = COALESCE((SELECT e.retry_at FROM job_executions e
WHERE e.idempotency_key = outbox.idempotency_key AND e.status = 'retry'
ORDER BY e.attempt DESC LIMIT 1), available_at),
envelope = jsonb_set(envelope::jsonb, '{attempt}', to_jsonb(COALESCE((SELECT e.attempt + 1
FROM job_executions e WHERE e.idempotency_key = outbox.idempotency_key
AND e.status = 'retry' ORDER BY e.attempt DESC LIMIT 1),
(envelope::jsonb ->> 'attempt')::bigint)))::text
WHERE id IN (SELECT o.id FROM outbox o WHERE o.status = 'published'
AND NOT EXISTS (SELECT 1 FROM job_executions e
WHERE e.idempotency_key = o.idempotency_key AND (e.status IN ('succeeded', 'dead_lettered')
OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned')))
ORDER BY o.id LIMIT $1 FOR UPDATE SKIP LOCKED)`)
	outboxPending = pg.Static("jobs.outbox.pending_count", `SELECT count(*) FROM outbox WHERE status = 'pending'`)
	deleteOutbox  = pg.Static("jobs.outbox.delete_published",
		`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE status = 'published'
AND published_at < $1 ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED)`)
)

// ErrBadEnvelope means an envelope cannot be stored: its payload is not a JSON object.
var ErrBadEnvelope = errors.New("pgstore: the envelope payload is not a JSON object")

// Enqueue adds an outbox row through ex and returns its id. A second call with the same queue and
// idempotency key writes nothing and returns the existing id, so a retried transaction announces
// its event once. now is the creation time; availableAt is the earliest publication time (a durable
// retry or a delayed job passes a later one).
func Enqueue(ctx context.Context, ex Execer, eventType string, q jobs.Queue, env job.Envelope, now, availableAt clock.Millis) (int64, error) {
	if len(env.Payload) == 0 || env.Payload[0] != '{' {
		return 0, ErrBadEnvelope
	}
	if _, ok := jobs.QueueByName(string(q)); !ok {
		return 0, fmt.Errorf("pgstore: unknown queue %q", q)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return 0, fmt.Errorf("pgstore: encode envelope: %w", err)
	}
	if _, err := ex.Exec(ctx, insertOutbox, env.JobID, eventType, q.Suffix(), string(raw), env.IdempotencyKey, int64(availableAt), int64(now)); err != nil {
		return 0, err
	}
	var id int64
	if err := ex.QueryRow(ctx, outboxIDByKey, q.Suffix(), env.IdempotencyKey).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// Row is a claimed outbox row.
type Row struct {
	ID             int64
	EventType      string
	Queue          jobs.Queue
	Envelope       job.Envelope
	IdempotencyKey string
	Attempts       uint32
	// LeaseUntil is the end of this claim's lease. The *Claimed operations change a row only while
	// it still carries this value, so a claimant whose lease ran out cannot touch a row that
	// another claimant now holds.
	LeaseUntil clock.Millis
}

// Outbox is the dispatcher's view of the outbox table.
type Outbox struct{ db DB }

// NewOutbox returns an outbox over db.
func NewOutbox(db DB) *Outbox { return &Outbox{db: db} }

type claimed struct {
	id                              int64
	eventType, queue, envelope, key string
	attempts, available             int64
}

// Claim leases up to limit due pending rows of the given queues, oldest first, until
// now+ClaimLease. Concurrent callers receive disjoint rows. A caller that holds back a full queue
// leaves it out, so its rows cannot fill the batch and hide the rows behind them. A row that can
// never be decoded is parked as failed instead of blocking the rows behind it.
func (o *Outbox) Claim(ctx context.Context, now clock.Millis, limit int, queues []jobs.Queue) ([]Row, error) {
	if len(queues) == 0 || limit < 1 {
		return nil, nil
	}
	names := make([]string, len(queues))
	for i, q := range queues {
		names[i] = q.Suffix()
	}
	lease := now.Plus(ClaimLease)
	rs, err := o.db.Query(ctx, claimOutbox, int64(now), names, int64(limit), int64(lease))
	if err != nil {
		return nil, err
	}
	var got []claimed
	for rs.Next() {
		var r claimed
		if err := rs.Scan(&r.id, &r.eventType, &r.queue, &r.envelope, &r.key, &r.attempts, &r.available); err != nil {
			rs.Close()
			return nil, err
		}
		got = append(got, r)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	sort.Slice(got, func(i, j int) bool { return got[i].id < got[j].id }) // RETURNING has no defined order
	out := make([]Row, 0, len(got))
	for _, r := range got {
		q, ok := jobs.QueueBySuffix(r.queue)
		var env job.Envelope
		var reason string
		switch {
		case !ok:
			reason = "unknown queue in outbox row"
		case json.Unmarshal([]byte(r.envelope), &env) != nil:
			reason = "undecodable envelope in outbox row"
		}
		if reason != "" {
			// Guarded: the lease may already have run out and the row been claimed again.
			if err := o.MarkAttemptFailedClaimed(ctx, r.id, lease, now, reason, 1); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, Row{ID: r.id, EventType: r.eventType, Queue: q, Envelope: env, IdempotencyKey: r.key,
			Attempts: clampAttempts(r.attempts), LeaseUntil: clock.Millis(r.available)})
	}
	return out, nil
}

func clampAttempts(n int64) uint32 {
	switch {
	case n < 0:
		return 0
	case n > int64(^uint32(0)):
		return ^uint32(0)
	}
	return uint32(n)
}

// Release gives a claimed row back at once without counting an attempt.
func (o *Outbox) Release(ctx context.Context, id int64, now clock.Millis) error {
	_, err := o.db.Exec(ctx, releaseOutbox, int64(now), id)
	return err
}

// ReleaseClaimed is Release for a claim: it does nothing once the lease ended and the row was
// claimed again.
func (o *Outbox) ReleaseClaimed(ctx context.Context, r Row, now clock.Millis) error {
	_, err := o.db.Exec(ctx, releaseClaimedOutbox, int64(now), r.ID, int64(r.LeaseUntil))
	return err
}

// MarkPublished records a published row and drops its claim lease, so a later recovery finds it
// due at once instead of after the lease.
func (o *Outbox) MarkPublished(ctx context.Context, id int64, now clock.Millis) error {
	_, err := o.db.Exec(ctx, markPublished, int64(now), id)
	return err
}

// MarkPublishedClaimed is MarkPublished for a claim: it does nothing once the lease ended and the
// row was claimed again or finished by the new claimant.
func (o *Outbox) MarkPublishedClaimed(ctx context.Context, r Row, now clock.Millis) error {
	_, err := o.db.Exec(ctx, markPublishedClaimed, int64(now), r.ID, int64(r.LeaseUntil))
	return err
}

// MarkAttemptFailed records a failed publish: it counts the attempt, delays the row to retryAt
// and parks it as failed once the attempts reach maxAttempts. The message is cut to 500 characters.
func (o *Outbox) MarkAttemptFailed(ctx context.Context, id int64, retryAt clock.Millis, msg string, maxAttempts int) error {
	return o.markFailed(ctx, id, nil, retryAt, msg, maxAttempts)
}

// MarkAttemptFailedClaimed is MarkAttemptFailed for a claim whose lease ends at leaseUntil.
func (o *Outbox) MarkAttemptFailedClaimed(ctx context.Context, id int64, leaseUntil, retryAt clock.Millis, msg string, maxAttempts int) error {
	l := int64(leaseUntil)
	return o.markFailed(ctx, id, &l, retryAt, msg, maxAttempts)
}

func (o *Outbox) markFailed(ctx context.Context, id int64, lease *int64, retryAt clock.Millis, msg string, maxAttempts int) error {
	if r := []rune(msg); len(r) > maxErrorLen {
		msg = string(r[:maxErrorLen])
	}
	var l any
	if lease != nil {
		l = *lease
	}
	_, err := o.db.Exec(ctx, markFailed, int64(retryAt), msg, int64(maxAttempts), id, l)
	return err
}

// RecoverUnfinished puts published rows back to pending when their job has not reached a final
// state, at most batch per call; call it until it returns 0. It is the repair after Redis lost
// its data; consumers tolerate the duplicates.
//
// A job is final when an execution row for its idempotency key is succeeded, dead_lettered, or
// failed for a reason other than Abandoned (a worker that died). Everything else (never started,
// running, waiting for a retry, abandoned) is unfinished. A job waiting for a retry resumes at the
// next attempt number and its stored due time, so attempt limits and back-off survive the loss.
func (o *Outbox) RecoverUnfinished(ctx context.Context, batch int) (int64, error) {
	return o.db.Exec(ctx, recoverOutbox, int64(batch))
}

// PendingCount is the number of rows waiting to be published (including delayed ones).
func (o *Outbox) PendingCount(ctx context.Context) (int64, error) {
	var n int64
	if err := o.db.QueryRow(ctx, outboxPending).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// DeletePublishedBefore removes up to batch published rows older than cutoff.
func (o *Outbox) DeletePublishedBefore(ctx context.Context, cutoff clock.Millis, batch int) (int64, error) {
	return o.db.Exec(ctx, deleteOutbox, int64(cutoff), int64(batch))
}
