package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

// flakyTransport lets a test break single operations of the real transport.
type flakyTransport struct {
	jobs.Transport
	publishErr error
	depth      func(q jobs.Queue) (int64, error)
	epochErr   error
}

func (f *flakyTransport) Publish(ctx context.Context, q jobs.Queue, e job.Envelope) error {
	if f.publishErr != nil {
		return f.publishErr
	}
	return f.Transport.Publish(ctx, q, e)
}

func (f *flakyTransport) Depth(ctx context.Context, q jobs.Queue) (int64, error) {
	if f.depth != nil {
		return f.depth(q)
	}
	return f.Transport.Depth(ctx, q)
}

func (f *flakyTransport) Epoch(ctx context.Context) (bool, error) {
	if f.epochErr != nil {
		return false, f.epochErr
	}
	return f.Transport.Epoch(ctx)
}

// flakyOutbox breaks single operations of the real outbox.
type flakyOutbox struct {
	jobs.Outbox
	failMarkPublished int
	recoverErr        error
}

func (f *flakyOutbox) MarkPublishedClaimed(ctx context.Context, r jobs.OutboxRow, now clock.Millis) error {
	if f.failMarkPublished > 0 {
		f.failMarkPublished--
		return errors.New("simulated crash after publishing")
	}
	return f.Outbox.MarkPublishedClaimed(ctx, r, now)
}

func (f *flakyOutbox) RecoverUnfinished(ctx context.Context, batch int) (int64, error) {
	if f.recoverErr != nil {
		return 0, f.recoverErr
	}
	return f.Outbox.RecoverUnfinished(ctx, batch)
}

func TestATickPublishesDueRowsAndMarksThemPublished(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	a := r.enqueue(1, "a", jobs.Notifications)
	b := r.enqueue(2, "b", jobs.MarketOrders)
	rep, err := r.dispatcher().Tick(ctx)
	if err != nil || rep.Published != 2 || rep.Failed != 0 || rep.HeldBack != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	for _, id := range []int64{a, b} {
		if s, _, _ := r.outboxStatus(id); s != "published" {
			t.Errorf("row %d is %s", id, s)
		}
	}
	got, _ := r.q.Read(ctx, jobs.Notifications, "w", 10)
	var env job.Envelope
	if len(got) != 1 || json.Unmarshal([]byte(got[0].Raw), &env) != nil || env.JobID != uuid(1) || env.IdempotencyKey != "a" {
		t.Fatalf("stream content %+v", got)
	}
	if rep, _ := r.dispatcher().Tick(ctx); rep.Published != 0 {
		t.Fatalf("a second tick published %d rows again", rep.Published)
	}
}

func TestAFullQueueIsHeldBackWithoutHidingTheRowsOfOtherQueues(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ { // fills Notifications to the backpressure limit
		_ = r.q.Publish(ctx, jobs.Notifications, envelope(100+i, "pre", "TestJob"))
	}
	r.cfg.OutboxBatch = 1 // a batch of one: a full queue's row would be the only candidate if it were claimed
	blocked := r.enqueue(1, "blocked", jobs.Notifications)
	open := r.enqueue(2, "open", jobs.Maintenance)
	rep, err := r.dispatcher().Tick(ctx)
	if err != nil || rep.Published != 1 || rep.HeldBack != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if s, _, _ := r.outboxStatus(open); s != "published" {
		t.Fatalf("the open queue's row is %s", s)
	}
	if s, attempts, _ := r.outboxStatus(blocked); s != "pending" || attempts != 0 {
		t.Fatalf("the held-back row changed: %s attempts %d", s, attempts)
	}
	// Once the queue drains, the row goes out.
	got, _ := r.q.Read(ctx, jobs.Notifications, "w", 10)
	for _, d := range got {
		_ = r.q.Ack(ctx, d)
	}
	r.cfg.OutboxBatch = 10
	if rep, _ := r.dispatcher().Tick(ctx); rep.Published != 1 {
		t.Fatalf("after draining: %+v", rep)
	}
}

// The queue fills between the depth check and the claim: the row is given back at once instead of
// hiding behind its claim lease.
func TestARowClaimedForAQueueThatFilledUpIsReleasedAtOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.enqueue(1, "a", jobs.Notifications)
	calls := 0
	tr := &flakyTransport{Transport: r.q, depth: func(q jobs.Queue) (int64, error) {
		if q != jobs.Notifications {
			return 0, nil
		}
		calls++
		if calls == 1 {
			return 0, nil // the pre-claim check: open
		}
		return 99, nil // the check before publishing: full
	}}
	rep, err := jobs.NewDispatcher(r.out, tr, r.cfg, r.deps()).Tick(ctx)
	if err != nil || rep.Published != 0 || rep.HeldBack != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if s, attempts, avail := r.outboxStatus(id); s != "pending" || attempts != 0 || avail != int64(r.clk.Now()) {
		t.Fatalf("%s attempts %d available %d (now %d): the row must be due again immediately", s, attempts, avail, r.clk.Now())
	}
}

func TestAPublishFailureBacksTheRowOffStopsTheBatchAndReleasesTheRest(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	first := r.enqueue(1, "a", jobs.Notifications)
	second := r.enqueue(2, "b", jobs.Notifications)
	tr := &flakyTransport{Transport: r.q, publishErr: errors.New("redis publish failed: server unreachable or timed out")}
	rep, err := jobs.NewDispatcher(r.out, tr, r.cfg, r.deps()).Tick(ctx)
	if err != nil || rep.Failed != 1 || rep.Published != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	// FixedJitter(1): the first back-off is the full base delay.
	if s, attempts, avail := r.outboxStatus(first); s != "pending" || attempts != 1 || avail != int64(r.clk.Now().Plus(time.Second)) {
		t.Fatalf("first row: %s attempts %d available %d", s, attempts, avail)
	}
	if s, attempts, avail := r.outboxStatus(second); s != "pending" || attempts != 0 || avail != int64(r.clk.Now()) {
		t.Fatalf("the rest of the batch must go back untouched: %s attempts %d available %d", s, attempts, avail)
	}
	// The back-off grows with every failed attempt and the row is never parked as failed.
	r.clk.Advance(time.Second)
	_, _ = jobs.NewDispatcher(r.out, tr, r.cfg, r.deps()).Tick(ctx)
	if s, attempts, avail := r.outboxStatus(first); s != "pending" || attempts != 2 || avail != int64(r.clk.Now().Plus(2*time.Second)) {
		t.Fatalf("second failure: %s attempts %d available %d", s, attempts, avail)
	}
}

// Publishing and marking are two steps. A crash between them republishes the row: at-least-once
// delivery, which consumers absorb through the idempotency key.
func TestACrashBetweenPublishingAndMarkingRepublishesTheRowAfterItsLease(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.enqueue(1, "a", jobs.Notifications)
	ob := &flakyOutbox{Outbox: r.out, failMarkPublished: 1}
	d := jobs.NewDispatcher(ob, r.q, r.cfg, r.deps())
	if _, err := d.Tick(ctx); err == nil {
		t.Fatal("the crash was swallowed")
	}
	if n := r.depth(jobs.Notifications); n != 1 {
		t.Fatalf("depth %d", n)
	}
	if rep, _ := d.Tick(ctx); rep.Published != 0 {
		t.Fatal("the row was published again while still leased")
	}
	r.clk.Advance(pgstore.ClaimLease + time.Second)
	if rep, err := d.Tick(ctx); err != nil || rep.Published != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if n := r.depth(jobs.Notifications); n != 2 {
		t.Fatalf("depth %d, want the duplicate that at-least-once delivery allows", n)
	}
}

func TestReconcileAfterRedisLossRepublishesUnfinishedJobsOnceAndMarksTheEpoch(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	lost := r.enqueue(1, "lost", jobs.Notifications)
	done := r.enqueue(2, "done", jobs.Notifications)
	d := r.dispatcher()
	if rep, err := d.Tick(ctx); err != nil || rep.Published != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
	// "done" finished before Redis lost its data; "lost" did not.
	if err := r.exec.Start(ctx, envelope(2, "done", "TestJob"), r.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.exec.Finish(ctx, uuid(2), 0, jobs.Outcome{Status: jobs.StatusSucceeded}, r.clk.Now()); err != nil {
		t.Fatal(err)
	}
	r.ns.Wipe(ctx)
	if err := r.q.EnsureGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.q.Epoch(ctx); ok {
		t.Fatal("a wiped Redis still has its marker")
	}
	if n, err := d.Reconcile(ctx); err != nil || n != 1 {
		t.Fatalf("reconcile reset %d rows (err %v), want only the unfinished one", n, err)
	}
	if ok, _ := r.q.Epoch(ctx); !ok {
		t.Fatal("the marker was not written")
	}
	if n, _ := d.Reconcile(ctx); n != 0 {
		t.Fatalf("a Redis that has its marker was reconciled again (%d)", n)
	}
	if rep, err := d.Tick(ctx); err != nil || rep.Published != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if s, _, _ := r.outboxStatus(lost); s != "published" {
		t.Fatalf("the unfinished job was not republished: %s", s)
	}
	if s, _, _ := r.outboxStatus(done); s != "published" {
		t.Fatalf("a finished job was touched: %s", s)
	}
	if got := r.depth(jobs.Notifications); got != 1 {
		t.Fatalf("depth %d: only the unfinished job may be republished", got)
	}
}

// The marker is written only after the reset succeeded: a crash in between must leave the repair
// to run again at the next start.
func TestTheEpochMarkerIsNotWrittenWhenTheResetFails(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ob := &flakyOutbox{Outbox: r.out, recoverErr: errors.New("simulated failure")}
	d := jobs.NewDispatcher(ob, r.q, r.cfg, r.deps())
	if _, err := d.Reconcile(ctx); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if ok, _ := r.q.Epoch(ctx); ok {
		t.Fatal("the marker was written although the reset failed")
	}
}

func TestRunStopsOnShutdownWithoutStartingAnotherBatchAndSurvivesAnOutage(t *testing.T) {
	r := newRig(t)
	r.enqueue(1, "a", jobs.Notifications)
	ctx, cancel := context.WithCancel(context.Background())
	// A Redis outage: every operation fails. Run must keep going, not return.
	outage := errors.New("redis down")
	tr := &flakyTransport{Transport: r.q, depth: func(jobs.Queue) (int64, error) { return 0, outage }, publishErr: outage, epochErr: outage}
	waits := 0
	d := jobs.NewDispatcher(r.out, tr, r.cfg, r.deps())
	d.SetPacer(func(ctx context.Context, _ time.Duration) error {
		waits++
		r.clk.Advance(10 * time.Second) // the poll interval passes
		if waits == 3 {
			cancel()
		}
		return ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v on shutdown", err)
	}
	if waits != 3 {
		t.Fatalf("waited %d times", waits)
	}
	if n := r.depth(jobs.Notifications); n != 0 {
		t.Fatalf("something was published during the outage: %d", n)
	}
}
