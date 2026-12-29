package pgstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

func schedules(t *testing.T) (env, *pgstore.Schedules) {
	t.Helper()
	e := setup(t)
	return e, pgstore.NewSchedules(e.pool)
}

func spec(key string, q jobs.Queue, interval time.Duration, first clock.Millis) pgstore.ScheduleSpec {
	return pgstore.ScheduleSpec{Key: key, Queue: q, JobType: "SendNotification", SchemaVersion: 1,
		Payload: json.RawMessage(`{"k":"` + key + `"}`), Interval: interval, FirstRunAt: first}
}

// fire builds the envelope the engine would: a fresh job id per schedule key and the idempotency
// key "{schedule key}@{due time}".
func fire(next func(jobs.ScheduledJob) clock.Millis) func(jobs.ScheduledJob) jobs.Fire {
	return func(s jobs.ScheduledJob) jobs.Fire {
		env := job.Envelope{JobID: uuid(int(s.Key[len(s.Key)-1]) + 100), JobType: s.JobType, SchemaVersion: s.SchemaVersion, CreatedAt: 1,
			ScheduledFor: int64(s.NextRunAt), CorrelationID: uuid(900), IdempotencyKey: fmt.Sprintf("%s@%d", s.Key, s.NextRunAt), Payload: s.Payload}
		return jobs.Fire{Envelope: env, Next: next(s)}
	}
}

func TestDueReturnsEnabledSchedulesOfTheAskedQueuesOldestFirstWithinTheLimit(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	for _, sp := range []pgstore.ScheduleSpec{
		spec("b", jobs.Notifications, time.Minute, now.Plus(-time.Second)),
		spec("a", jobs.Notifications, time.Minute, now.Plus(-time.Second)),
		spec("early", jobs.Notifications, 0, now.Plus(-time.Hour)),
		spec("future", jobs.Notifications, time.Minute, now.Plus(time.Hour)),
		spec("other-queue", jobs.Maintenance, time.Minute, now.Plus(-time.Hour)),
		spec("off", jobs.Notifications, time.Minute, now.Plus(-time.Hour)),
	} {
		if err := s.Upsert(ctx, sp, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetEnabled(ctx, "off", false, now); err != nil {
		t.Fatal(err)
	}
	due, err := s.Due(ctx, now, 10, []jobs.Queue{jobs.Notifications})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, d := range due {
		keys = append(keys, d.Key)
	}
	if fmt.Sprint(keys) != "[early a b]" {
		t.Fatalf("due %v, want [early a b] (oldest first, ties by key)", keys)
	}
	if limited, _ := s.Due(ctx, now, 1, jobs.AllQueues); len(limited) != 1 || limited[0].Key != "early" && limited[0].Key != "other-queue" {
		t.Fatalf("limit not applied: %+v", limited)
	}
	if none, _ := s.Due(ctx, now, 10, nil); len(none) != 0 {
		t.Fatal("no queues asked, schedules returned")
	}
	if n, _ := s.CountEnabled(ctx); n != 5 {
		t.Fatalf("enabled %d", n)
	}
}

func TestAScheduleThatCannotBeDecodedIsDisabledAndTheOthersStillRun(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	_ = s.Upsert(ctx, spec("good", jobs.Notifications, time.Minute, now), now)
	c := pgtest.Connect(t, e.db)
	if _, err := c.Exec(ctx, `INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
		VALUES ('bad', 'jobs:notifications', 'T', 1, 'not json', 60000, $1, 1, $1)`, int64(now)); err != nil {
		t.Fatal(err)
	}
	due, err := s.Due(ctx, now, 10, []jobs.Queue{jobs.Notifications})
	if err != nil || len(due) != 1 || due[0].Key != "good" {
		t.Fatalf("due %+v err %v", due, err)
	}
	var enabled int
	_ = c.QueryRow(ctx, `SELECT enabled FROM scheduled_jobs WHERE schedule_key = 'bad'`).Scan(&enabled)
	if enabled != 0 {
		t.Fatal("the undecodable schedule was not disabled")
	}
}

func TestFireDueEnqueuesTheJobAndAdvancesARecurringScheduleInOneTransaction(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	_ = s.Upsert(ctx, spec("every", jobs.Notifications, time.Minute, now.Plus(-time.Second)), now)
	_ = s.Upsert(ctx, spec("once", jobs.Maintenance, 0, now.Plus(-time.Second)), now)
	planned, _ := s.Due(ctx, now, 10, jobs.AllQueues)
	next := now.Plus(time.Minute)
	n, err := s.FireDue(ctx, now, planned, fire(func(jobs.ScheduledJob) clock.Millis { return next }))
	if err != nil || n != 2 {
		t.Fatalf("fired %d err %v", n, err)
	}
	c := pgtest.Connect(t, e.db)
	var nextRun int64
	_ = c.QueryRow(ctx, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'every'`).Scan(&nextRun)
	var once int
	_ = c.QueryRow(ctx, `SELECT count(*) FROM scheduled_jobs WHERE schedule_key = 'once'`).Scan(&once)
	var ob int
	_ = c.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE event_type = 'ScheduledJobDue' AND idempotency_key IN ($1, $2)`,
		fmt.Sprintf("every@%d", now.Plus(-time.Second)), fmt.Sprintf("once@%d", now.Plus(-time.Second))).Scan(&ob)
	if nextRun != int64(next) || once != 0 || ob != 2 {
		t.Fatalf("next %d (want %d), one-shot rows left %d, outbox rows %d", nextRun, next, once, ob)
	}
	// Nothing is due any more.
	if again, _ := s.Due(ctx, now, 10, jobs.AllQueues); len(again) != 0 {
		t.Fatalf("still due: %+v", again)
	}
}

// Two schedulers planned the same row. The second finds it advanced and fires nothing.
func TestAStalePlanFiresNothingAndDoesNotTouchAChangedSchedule(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	_ = s.Upsert(ctx, spec("x", jobs.Notifications, time.Minute, now.Plus(-time.Second)), now)
	planned, _ := s.Due(ctx, now, 10, jobs.AllQueues)
	// The schedule is replaced between planning and committing.
	_ = s.Upsert(ctx, spec("x", jobs.Notifications, time.Hour, now.Plus(-time.Second)), now)
	n, err := s.FireDue(ctx, now, planned, fire(func(jobs.ScheduledJob) clock.Millis { return now.Plus(time.Hour) }))
	if err != nil || n != 0 {
		t.Fatalf("fired %d err %v", n, err)
	}
	if c, _ := e.out.PendingCount(ctx); c != 0 {
		t.Fatalf("%d outbox rows written for a stale plan", c)
	}
	// A schedule removed since planning is skipped too.
	_ = s.Remove(ctx, "x")
	if n, err := s.FireDue(ctx, now, planned, fire(func(jobs.ScheduledJob) clock.Millis { return 1 })); err != nil || n != 0 {
		t.Fatalf("fired %d err %v after removal", n, err)
	}
}

func TestConcurrentSchedulersFireADueTimeExactlyOnce(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	for i := 0; i < 5; i++ {
		_ = s.Upsert(ctx, spec(fmt.Sprintf("s%d", i), jobs.Notifications, time.Minute, now.Plus(-time.Second)), now)
	}
	planned, _ := s.Due(ctx, now, 10, jobs.AllQueues)
	var wg sync.WaitGroup
	total := make([]int, 4)
	for i := range total {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := s.FireDue(ctx, now, planned, fire(func(jobs.ScheduledJob) clock.Millis { return now.Plus(time.Minute) }))
			if err != nil {
				t.Error(err)
			}
			total[i] = n
		}()
	}
	wg.Wait()
	sum := 0
	for _, n := range total {
		sum += n
	}
	if p, _ := e.out.PendingCount(ctx); sum != 5 || p != 5 {
		t.Fatalf("fired %v (sum %d) with %d outbox rows, want 5 each", total, sum, p)
	}
}

// If the outbox insert fails, the schedule must not move: otherwise the due time would be lost.
func TestAFailedEnqueueLeavesTheScheduleWhereItWas(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	enqueue(t, e, 7, "taken", jobs.Maintenance) // job id uuid(7) is taken
	_ = s.Upsert(ctx, spec("x", jobs.Notifications, time.Minute, now.Plus(-time.Second)), now)
	planned, _ := s.Due(ctx, now, 10, jobs.AllQueues)
	_, err := s.FireDue(ctx, now, planned, func(sc jobs.ScheduledJob) jobs.Fire {
		f := fire(func(jobs.ScheduledJob) clock.Millis { return now.Plus(time.Minute) })(sc)
		f.Envelope.JobID = uuid(7)
		return f
	})
	if err == nil {
		t.Fatal("the failure was swallowed")
	}
	var nextRun int64
	_ = pgtest.Connect(t, e.db).QueryRow(ctx, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'x'`).Scan(&nextRun)
	if nextRun != int64(now.Plus(-time.Second)) {
		t.Fatalf("the schedule moved to %d although its job was not queued", nextRun)
	}
}

func TestInsertIfAbsentKeepsAnExistingScheduleAndUpsertReplacesIt(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	if ok, err := s.InsertIfAbsent(ctx, spec("x", jobs.Notifications, time.Minute, now), now); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, _ := s.InsertIfAbsent(ctx, spec("x", jobs.Notifications, time.Hour, now.Plus(time.Hour)), now); ok {
		t.Fatal("an existing schedule was replaced")
	}
	_ = s.SetEnabled(ctx, "x", false, now)
	_ = s.Upsert(ctx, spec("x", jobs.Notifications, time.Hour, now.Plus(-time.Minute)), now)
	var enabled int
	var interval int64
	_ = pgtest.Connect(t, e.db).QueryRow(ctx, `SELECT enabled, interval_ms FROM scheduled_jobs WHERE schedule_key = 'x'`).Scan(&enabled, &interval)
	if enabled != 0 || interval != time.Hour.Milliseconds() {
		t.Fatalf("upsert must replace the definition but keep the enabled flag: enabled %d interval %d", enabled, interval)
	}
}

func TestScheduleHelpersRunInTheCallersTransactionAndRollBackWithIt(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	boom := errors.New("boom")
	err := e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		added, err := pgstore.InsertScheduleIfAbsent(ctx, tx, spec("m:1", jobs.MarketOrders, time.Minute, now), now)
		if err != nil || !added {
			t.Fatalf("added=%v err=%v", added, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v", err)
	}
	if n, _ := s.CountEnabled(ctx); n != 0 {
		t.Fatalf("a rolled-back transaction left %d schedules", n)
	}

	err = e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		for _, k := range []string{"m:1", "m:2", "other"} {
			if _, err := pgstore.InsertScheduleIfAbsent(ctx, tx, spec(k, jobs.MarketOrders, time.Minute, now), now); err != nil {
				return err
			}
		}
		again, err := pgstore.InsertScheduleIfAbsent(ctx, tx, spec("m:1", jobs.MarketOrders, time.Hour, now.Plus(time.Hour)), now)
		if err != nil || again {
			t.Fatalf("an existing key must be left alone: again=%v err=%v", again, err)
		}
		keys, err := pgstore.ScheduleKeysWithPrefix(ctx, tx, "m:")
		if err != nil || len(keys) != 2 || keys[0] != "m:1" || keys[1] != "m:2" {
			t.Fatalf("keys=%v err=%v", keys, err)
		}
		if err := pgstore.SetScheduleInterval(ctx, tx, "m:1", 5*time.Minute, now); err != nil {
			return err
		}
		if err := pgstore.AdvanceSchedule(ctx, tx, "m:2", now.Plus(time.Hour)); err != nil {
			return err
		}
		return pgstore.RemoveSchedule(ctx, tx, "other")
	})
	if err != nil {
		t.Fatal(err)
	}
	due, err := s.Due(ctx, now, 10, []jobs.Queue{jobs.MarketOrders})
	if err != nil || len(due) != 1 || due[0].Key != "m:1" || due[0].Interval != 5*time.Minute || due[0].NextRunAt != now {
		t.Fatalf("due=%+v err=%v (interval must change, next run must not, m:2 was pushed out, other was removed)", due, err)
	}
}
