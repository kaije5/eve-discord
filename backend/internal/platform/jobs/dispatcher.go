package jobs

import (
	"context"
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
)

// TickReport says what one dispatcher pass did.
type TickReport struct{ Published, Failed, HeldBack int }

// recoveryBatch is how many rows one repair statement resets after a Redis loss.
const recoveryBatch = 500

// Dispatcher publishes pending outbox rows to the queues. Publishing and marking are two steps; a
// crash between them republishes the row after its claim lease, and consumers absorb that through
// the idempotency key. Exactly one dispatcher should run per deployment.
type Dispatcher struct {
	out  Outbox
	tr   Transport
	cfg  Config
	d    Deps
	pace Pacer
}

// NewDispatcher returns a dispatcher over an outbox and a transport.
func NewDispatcher(out Outbox, tr Transport, cfg Config, deps Deps) *Dispatcher {
	return &Dispatcher{out: out, tr: tr, cfg: cfg, d: deps.withDefaults(), pace: sleepPacer}
}

// SetPacer replaces how Run waits between passes.
func (d *Dispatcher) SetPacer(p Pacer) { d.pace = p }

// Tick publishes one batch. A transport error stops the batch: the failed row backs off and the
// rest are given back at once.
func (d *Dispatcher) Tick(ctx context.Context) (TickReport, error) {
	now := d.d.Clock.Now()
	var rep TickReport
	// Full queues are left out of the claim: their rows would fill every batch and hide the rows of
	// queues that have room. An unreadable depth counts as open; the publish then fails and backs
	// the row off.
	open := make([]Queue, 0, len(AllQueues))
	for _, q := range AllQueues {
		if depth, err := d.tr.Depth(ctx, q); err == nil && depth >= d.cfg.BackpressureLimit {
			rep.HeldBack++
		} else {
			open = append(open, q)
		}
	}
	rows, err := d.out.Claim(ctx, now, d.cfg.OutboxBatch, open)
	if err != nil {
		return rep, err
	}
	policy := RetryPolicy{Base: d.cfg.RetryBase, Max: d.cfg.RetryMax, MaxAttempts: math.MaxUint32}
	for i, row := range rows {
		depth, derr := d.tr.Depth(ctx, row.Queue)
		if derr == nil && depth >= d.cfg.BackpressureLimit {
			rep.HeldBack++
			// Claimed but not published: give the row back now, or its lease would hide it from
			// the next pass although the queue may drain in between.
			if err := d.out.ReleaseClaimed(ctx, row, now); err != nil {
				return rep, err
			}
			continue
		}
		perr := derr
		if perr == nil {
			perr = d.tr.Publish(ctx, row.Queue, row.Envelope)
		}
		if perr == nil {
			if err := d.out.MarkPublishedClaimed(ctx, row, d.d.Clock.Now()); err != nil {
				return rep, err
			}
			rep.Published++
			d.d.Log.Info("job enqueued", "job_id", row.Envelope.JobID, "correlation_id", row.Envelope.CorrelationID,
				"job_type", row.Envelope.JobType, "queue", string(row.Queue), "attempt", row.Envelope.Attempt)
			continue
		}
		// The transport is in trouble, which is transient: back off, keep the row pending, stop the
		// batch and give the claimed rows behind it back.
		delay := policy.Decide(row.Attempts+1, fault.Retry{Class: fault.ClassTransient}, d.d.Jitter).After
		if err := d.out.MarkAttemptFailedClaimed(ctx, row.ID, row.LeaseUntil, now.Plus(delay), perr.Error(), math.MaxInt32); err != nil {
			return rep, err
		}
		rep.Failed++
		for _, rest := range rows[i+1:] {
			if err := d.out.ReleaseClaimed(ctx, rest, now); err != nil {
				return rep, err
			}
		}
		break
	}
	d.d.Metrics.published.Add(uint64(rep.Published))
	d.d.Metrics.publishFailed.Add(uint64(rep.Failed))
	d.d.Metrics.heldBack.Add(uint64(rep.HeldBack))
	return rep, nil
}

// Reconcile is the repair after the queue server lost its data. A server without the epoch marker
// is new or lost everything, so every published row whose job has not reached a final state is
// published again (Outbox.RecoverUnfinished); the durable execution records, not any retention
// window, decide what is unfinished. The marker is written only after the reset succeeded: a crash
// in between leaves the repair to run again. It returns the rows reset.
func (d *Dispatcher) Reconcile(ctx context.Context) (int64, error) {
	present, err := d.tr.Epoch(ctx)
	if err != nil || present {
		return 0, err
	}
	var total int64
	for {
		n, err := d.out.RecoverUnfinished(ctx, recoveryBatch)
		if err != nil {
			return total, err
		}
		total += n
		if n < recoveryBatch {
			break
		}
	}
	return total, d.tr.MarkEpoch(ctx)
}

// Run polls until ctx ends. An unreachable Redis or PostgreSQL never ends the loop. Once shutdown
// is requested no further batch starts, however long the backlog.
func (d *Dispatcher) Run(ctx context.Context) error {
	inOutage := false
	for ctx.Err() == nil {
		switch n, err := d.Reconcile(ctx); {
		case err != nil:
			d.d.Log.Warn("redis loss reconcile failed; will retry", "error", err)
		case n > 0:
			d.d.Log.Warn("redis lost its data; republishing unfinished outbox rows", "rows", n)
		}
		rep, err := d.Tick(ctx)
		if err != nil {
			if !inOutage {
				d.d.Log.Warn("outbox dispatcher cannot publish; will keep retrying", "error", err)
				inOutage = true
			}
		} else {
			if inOutage {
				d.d.Log.Info("outbox dispatcher recovered")
				inOutage = false
			}
			if rep.Published > 0 {
				continue
			}
		}
		if d.pace(ctx, d.cfg.OutboxPollInterval) != nil {
			return nil
		}
	}
	return nil
}
