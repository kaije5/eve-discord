package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

func TestNextRunSkipsMissedSlotsAndSpreadsRunsByUpToATenthOfTheInterval(t *testing.T) {
	const minute = time.Minute
	cases := []struct {
		name     string
		previous clock.Millis
		now      clock.Millis
		jitter   float64
		want     clock.Millis
	}{
		{"on time", 1_000_000, 1_000_001, 0, 1_000_000 + 60_000},
		{"exactly due", 1_000_000, 1_000_000, 0, 1_000_000 + 60_000},
		{"3.5 intervals behind: one run, no catch-up burst", 1_000_000, 1_000_000 + 210_000, 0, 1_000_000 + 4*60_000},
		{"jitter adds up to a tenth", 1_000_000, 1_000_000, 1, 1_000_000 + 60_000 + 6_000},
		{"half jitter", 1_000_000, 1_000_000, 0.5, 1_000_000 + 60_000 + 3_000},
		{"jitter is clamped", 1_000_000, 1_000_000, 9, 1_000_000 + 60_000 + 6_000},
	}
	for _, c := range cases {
		if got := jobs.NextRun(c.previous, minute, c.now, c.jitter); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	// The result is always in the future of now, however late the scheduler is.
	if got := jobs.NextRun(0, time.Second, 10_000_000, 0); got <= 10_000_000 {
		t.Errorf("next run %d is not after now", got)
	}
	if got := jobs.NextRun(1<<62, time.Hour, 1<<62, 1); got < 1<<62 {
		t.Errorf("overflow: %d", got)
	}
}

func (r *rig) schedule(key string, q jobs.Queue, interval time.Duration, first clock.Millis) {
	r.t.Helper()
	err := r.sched.Upsert(context.Background(), pgstore.ScheduleSpec{Key: key, Queue: q, JobType: "TestJob", SchemaVersion: 1,
		Payload: json.RawMessage(`{"k":"` + key + `"}`), Interval: interval, FirstRunAt: first}, r.clk.Now())
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) scheduler() *jobs.Scheduler { return jobs.NewScheduler(r.sched, r.q, r.cfg, r.deps()) }

func TestATickEnqueuesDueSchedulesWithTheDueTimeInTheirKeyAndAdvancesThem(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	due := r.clk.Now().Plus(-time.Second)
	r.schedule("market-poll", jobs.MarketOrders, time.Minute, due)
	r.schedule("later", jobs.MarketOrders, time.Minute, r.clk.Now().Plus(time.Hour))
	n, err := r.scheduler().Tick(ctx)
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	rows, err := r.out.Claim(ctx, r.clk.Now(), 10, jobs.AllQueues)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	e := rows[0].Envelope
	if e.IdempotencyKey != fmt.Sprintf("market-poll@%d", due) || e.ScheduledFor != int64(due) || e.Attempt != 0 || e.JobType != "TestJob" ||
		e.JobID == e.CorrelationID || e.CreatedAt != int64(r.clk.Now()) || string(e.Payload) != `{"k":"market-poll"}` {
		t.Fatalf("%+v", e)
	}
	if rows[0].EventType != "ScheduledJobDue" || rows[0].Queue != jobs.MarketOrders {
		t.Fatalf("%+v", rows[0])
	}
	// Advanced past now: the same due time never fires twice.
	if again, _ := r.scheduler().Tick(ctx); again != 0 {
		t.Fatalf("fired %d again", again)
	}
}

func TestALongOutageProducesOneRunNotABurst(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.schedule("poll", jobs.Maintenance, time.Minute, r.clk.Now().Plus(-10*time.Hour))
	if n, _ := r.scheduler().Tick(ctx); n != 1 {
		t.Fatalf("fired %d", n)
	}
	if n, _ := r.scheduler().Tick(ctx); n != 0 {
		t.Fatalf("a missed slot fired later: %d", n)
	}
	var next int64
	_ = pgtest.Connect(t, r.db).QueryRow(ctx, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'poll'`).Scan(&next)
	if next <= int64(r.clk.Now()) {
		t.Fatalf("next run %d is not after now %d", next, r.clk.Now())
	}
}

func TestAOneShotScheduleFiresOnceAndIsRemoved(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.schedule("once", jobs.Maintenance, 0, r.clk.Now())
	if n, _ := r.scheduler().Tick(ctx); n != 1 {
		t.Fatalf("fired %d", n)
	}
	if c, _ := r.sched.CountEnabled(ctx); c != 0 {
		t.Fatalf("%d schedules left", c)
	}
}

func TestSchedulesOfAFullQueueWaitWhileOthersFire(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		_ = r.q.Publish(ctx, jobs.Notifications, envelope(100+i, "pre", "TestJob"))
	}
	r.schedule("blocked", jobs.Notifications, time.Minute, r.clk.Now())
	r.schedule("open", jobs.Maintenance, time.Minute, r.clk.Now())
	if n, err := r.scheduler().Tick(ctx); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	got, _ := r.q.Read(ctx, jobs.Notifications, "w", 10)
	for _, d := range got {
		_ = r.q.Ack(ctx, d)
	}
	if n, _ := r.scheduler().Tick(ctx); n != 1 {
		t.Fatalf("the held-back schedule did not fire once its queue drained: %d", n)
	}
}

func TestAnUnreadableQueueDepthDoesNotStopScheduling(t *testing.T) {
	r := newRig(t)
	r.schedule("a", jobs.Notifications, time.Minute, r.clk.Now())
	tr := &flakyTransport{Transport: r.q, depth: func(jobs.Queue) (int64, error) { return 0, errors.New("redis down") }}
	n, err := jobs.NewScheduler(r.sched, tr, r.cfg, r.deps()).Tick(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("%d %v: jobs only enter PostgreSQL here, so a Redis outage must not stop them", n, err)
	}
}

func TestTwoSchedulersThatPlannedTheSameRowsFireEachOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		r.schedule(fmt.Sprintf("s%d", i), jobs.Notifications, time.Minute, r.clk.Now())
	}
	a, b := r.scheduler(), r.scheduler()
	pa, _ := a.Plan(ctx)
	pb, _ := b.Plan(ctx)
	var wg sync.WaitGroup
	var na, nb int
	wg.Add(2)
	go func() { defer wg.Done(); na, _ = a.Commit(ctx, pa) }()
	go func() { defer wg.Done(); nb, _ = b.Commit(ctx, pb) }()
	wg.Wait()
	if na+nb != 6 {
		t.Fatalf("fired %d + %d, want 6 in total", na, nb)
	}
	if p, _ := r.out.PendingCount(ctx); p != 6 {
		t.Fatalf("%d outbox rows", p)
	}
}

func TestSchedulerRunKeepsGoingAfterATickFailsAndStopsOnShutdown(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	sch := &failingSchedules{Schedules: r.sched, fails: 2}
	s := jobs.NewScheduler(sch, r.q, r.cfg, r.deps())
	r.schedule("a", jobs.Notifications, time.Minute, r.clk.Now())
	waits := 0
	s.SetPacer(func(ctx context.Context, d time.Duration) error {
		waits++
		if d != r.cfg.SchedulerInterval {
			t.Errorf("waited %v, want the scheduler interval", d)
		}
		if waits == 4 {
			cancel()
		}
		return ctx.Err()
	})
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := r.out.PendingCount(context.Background()); p != 1 {
		t.Fatalf("%d outbox rows: the schedule must fire once after the failures", p)
	}
}

type failingSchedules struct {
	jobs.Schedules
	fails int
}

func (f *failingSchedules) Due(ctx context.Context, now clock.Millis, limit int, qs []jobs.Queue) ([]jobs.ScheduledJob, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("simulated database failure")
	}
	return f.Schedules.Due(ctx, now, limit, qs)
}
