package jobs

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

const (
	dueBatch = 100
	// jitterShare spreads recurring runs by up to this share of their interval.
	jitterShare = 0.1
)

// Scheduler turns due schedules into outbox rows. Due times live in PostgreSQL, so a Redis restart
// cannot lose a schedule. One tick enqueues the outbox rows and advances the schedules in a single
// transaction; Redis is read only before it (for backpressure), never inside it.
type Scheduler struct {
	sch  Schedules
	tr   Transport
	cfg  Config
	d    Deps
	pace Pacer
}

// NewScheduler returns a scheduler over a schedule store and a transport (read for queue depth).
func NewScheduler(sch Schedules, tr Transport, cfg Config, deps Deps) *Scheduler {
	return &Scheduler{sch: sch, tr: tr, cfg: cfg, d: deps.withDefaults(), pace: sleepPacer}
}

// SetPacer replaces how Run waits between ticks.
func (s *Scheduler) SetPacer(p Pacer) { s.pace = p }

// Tick plans and commits one pass and returns how many jobs it created.
func (s *Scheduler) Tick(ctx context.Context) (int, error) {
	planned, err := s.Plan(ctx)
	if err != nil {
		return 0, err
	}
	return s.Commit(ctx, planned)
}

// Plan returns the due schedules of queues that have room. Queue depth is read here, before any
// write transaction exists. A full queue is left out of the query itself, so its schedules cannot
// fill the batch and hide the ones behind them. Backpressure is a soft guard: a depth that cannot
// be read counts as open, because jobs only enter PostgreSQL here and the dispatcher applies its
// own limit.
func (s *Scheduler) Plan(ctx context.Context) ([]ScheduledJob, error) {
	open := make([]Queue, 0, len(AllQueues))
	for _, q := range AllQueues {
		depth, err := s.tr.Depth(ctx, q)
		if err != nil {
			s.d.Log.Warn("queue depth unreadable; scheduling anyway", "error", err, "queue", string(q))
		}
		if err != nil || depth < s.cfg.BackpressureLimit {
			open = append(open, q)
		}
	}
	return s.sch.Due(ctx, s.d.Clock.Now(), dueBatch, open)
}

// Commit fires the planned schedules in one transaction. A schedule changed, disabled, removed or
// fired by another scheduler since Plan is skipped.
func (s *Scheduler) Commit(ctx context.Context, planned []ScheduledJob) (int, error) {
	now := s.d.Clock.Now()
	// The identifiers and the jitter are drawn once per schedule, outside the transaction body, so a
	// retried transaction announces the same job.
	type ids struct {
		job, corr string
		jitter    float64
	}
	drawn := make(map[string]ids, len(planned))
	for _, p := range planned {
		drawn[p.Key] = ids{s.d.IDs.New(), s.d.IDs.New(), s.d.Jitter.Fraction()}
	}
	n, err := s.sch.FireDue(ctx, now, planned, func(p ScheduledJob) Fire {
		id := drawn[p.Key]
		f := Fire{Envelope: job.Envelope{
			JobID: id.job, JobType: p.JobType, SchemaVersion: p.SchemaVersion, CreatedAt: int64(now), ScheduledFor: int64(p.NextRunAt),
			Attempt: 0, CorrelationID: id.corr, IdempotencyKey: fmt.Sprintf("%s@%d", p.Key, int64(p.NextRunAt)), Payload: p.Payload,
		}}
		if p.Interval > 0 {
			f.Next = NextRun(p.NextRunAt, p.Interval, now, id.jitter)
		}
		return f
	})
	if err == nil {
		s.d.Metrics.scheduled.Add(uint64(n))
	}
	return n, err
}

// NextRun is the first slot after now on the schedule's grid, so downtime never causes a burst of
// catch-up runs, plus a spread of up to a tenth of the interval scaled by jitter (0..1).
func NextRun(previous clock.Millis, interval time.Duration, now clock.Millis, jitter float64) clock.Millis {
	step := max(interval.Milliseconds(), 1)
	behind := max(int64(now)-int64(previous), 0)
	slots := behind/step + 1
	base := satAdd(int64(previous), satMul(slots, step))
	spread := int64(float64(step) * jitterShare * math.Min(math.Max(jitter, 0), 1))
	return clock.Millis(satAdd(base, spread))
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func satMul(a, b int64) int64 {
	if a != 0 && b > math.MaxInt64/a {
		return math.MaxInt64
	}
	return a * b
}

// Run ticks every SchedulerInterval until ctx ends. A failing tick is logged once per outage and
// never ends the loop.
func (s *Scheduler) Run(ctx context.Context) error {
	inTrouble := false
	for ctx.Err() == nil {
		if _, err := s.Tick(ctx); err != nil {
			if !inTrouble {
				s.d.Log.Warn("scheduler tick failed; will keep retrying", "error", err)
				inTrouble = true
			}
		} else if inTrouble {
			s.d.Log.Info("scheduler recovered")
			inTrouble = false
		}
		if s.pace(ctx, s.cfg.SchedulerInterval) != nil {
			return nil
		}
	}
	return nil
}
