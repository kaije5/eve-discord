package jobs

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
)

// Metrics are the engine's in-process counters. Names follow the Rust deployment where an
// equivalent exists (jobs_queued_total, jobs_completed_total, jobs_failed_total,
// jobs_duplicate_total, job_duration_seconds, workers_active). Labels are fixed words, never a
// job id, key or user.
type Metrics struct {
	duration                                                    *observe.Histogram
	started, succeeded, retried, deadLettered, skippedDuplicate atomic.Uint64
	inFlight, maxInFlight                                       atomic.Int64
	panics, timeouts, leaseLost, redeliveryLimit, leaked        atomic.Uint64
	published, publishFailed, heldBack, scheduled, delayed      atomic.Uint64
}

// NewMetrics returns zeroed counters.
func NewMetrics() *Metrics { return &Metrics{duration: observe.StandardHistogram()} }

// Snapshot is a consistent-enough copy for tests and reports.
type Snapshot struct {
	Started, Succeeded, Retried, DeadLettered, SkippedDuplicate uint64
	InFlight, MaxInFlight                                       int64
	Panics, Timeouts, LeaseLost, RedeliveryLimit, Leaked        uint64
	Published, PublishFailed, HeldBack, Scheduled               uint64
}

func (m *Metrics) Snapshot() Snapshot {
	return Snapshot{
		Started: m.started.Load(), Succeeded: m.succeeded.Load(), Retried: m.retried.Load(), DeadLettered: m.deadLettered.Load(),
		SkippedDuplicate: m.skippedDuplicate.Load(), InFlight: m.inFlight.Load(), MaxInFlight: m.maxInFlight.Load(),
		Panics: m.panics.Load(), Timeouts: m.timeouts.Load(), LeaseLost: m.leaseLost.Load(), RedeliveryLimit: m.redeliveryLimit.Load(),
		Leaked: m.leaked.Load(), Published: m.published.Load(), PublishFailed: m.publishFailed.Load(), HeldBack: m.heldBack.Load(),
		Scheduled: m.scheduled.Load(),
	}
}

func (m *Metrics) jobStarted() {
	m.started.Add(1)
	n := m.inFlight.Add(1)
	for {
		cur := m.maxInFlight.Load()
		if n <= cur || m.maxInFlight.CompareAndSwap(cur, n) {
			return
		}
	}
}

func (m *Metrics) jobFinished(took time.Duration) {
	m.duration.Observe(took)
	m.inFlight.Add(-1)
}

// Render writes the engine's series.
func (m *Metrics) Render(_ context.Context, p *observe.Prom) {
	s := m.Snapshot()
	p.Counter("jobs_queued_total", "Jobs this process started running.", s.Started)
	p.Counter("jobs_completed_total", "Jobs that finished successfully.", s.Succeeded)
	p.CounterLabelled("jobs_failed_total", "Job attempts that failed, by what happened next.", []observe.Series{
		{Labels: []observe.Label{{Name: "outcome", Value: "retry"}}, Value: s.Retried},
		{Labels: []observe.Label{{Name: "outcome", Value: "dead_letter"}}, Value: s.DeadLettered},
	})
	p.Counter("jobs_duplicate_total", "Jobs skipped because they already finished.", s.SkippedDuplicate)
	p.Histogram("job_duration_seconds", "Handler run time of every job attempt.", m.duration)
	p.Gauge("workers_active", "Jobs running now.", uint64(max(s.InFlight, 0)))
	p.Gauge("workers_active_max", "Most jobs that ran at once since start.", uint64(max(s.MaxInFlight, 0)))
	p.CounterLabelled("job_incidents_total", "Job attempts cut short, by cause.", []observe.Series{
		{Labels: []observe.Label{{Name: "cause", Value: "panic"}}, Value: s.Panics},
		{Labels: []observe.Label{{Name: "cause", Value: "timeout"}}, Value: s.Timeouts},
		{Labels: []observe.Label{{Name: "cause", Value: "lease_lost"}}, Value: s.LeaseLost},
		{Labels: []observe.Label{{Name: "cause", Value: "redelivery_limit"}}, Value: s.RedeliveryLimit},
		{Labels: []observe.Label{{Name: "cause", Value: "handler_not_stopped"}}, Value: s.Leaked},
	})
	p.CounterLabelled("outbox_dispatch_total", "Outbox rows handled by the dispatcher, by result.", []observe.Series{
		{Labels: []observe.Label{{Name: "result", Value: "published"}}, Value: s.Published},
		{Labels: []observe.Label{{Name: "result", Value: "failed"}}, Value: s.PublishFailed},
		{Labels: []observe.Label{{Name: "result", Value: "held_back"}}, Value: s.HeldBack},
	})
	p.Counter("scheduled_jobs_fired_total", "Scheduled jobs the scheduler enqueued.", s.Scheduled)
}
