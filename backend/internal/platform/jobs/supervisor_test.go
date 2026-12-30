package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

// --- helpers -------------------------------------------------------------------------------

func reg(jobType string, q jobs.Queue, h jobs.Handler, o jobs.Options) jobs.Registration {
	return jobs.Registration{Type: jobType, Queue: q, Min: 1, Current: 1, Handler: h, Options: o}
}

func (r *rig) ready(regs ...jobs.Registration) *jobs.Ready {
	r.t.Helper()
	var reg jobs.Registry
	for _, x := range regs {
		reg.Register(x)
	}
	ready, err := reg.Ready()
	if err != nil {
		r.t.Fatal(err)
	}
	return ready
}

func (r *rig) supervisor(ready *jobs.Ready) *jobs.Supervisor {
	return jobs.NewSupervisor(r.exec, r.q, r.lease, ready, r.cfg, r.deps())
}

// post puts a message straight into a stream, as the dispatcher would.
func (r *rig) post(n int, key, jobType string, q jobs.Queue) job.Envelope {
	r.t.Helper()
	e := envelope(n, key, jobType)
	if err := r.q.Publish(context.Background(), q, e); err != nil {
		r.t.Fatal(err)
	}
	return e
}

// step runs one polling pass and waits for every job it started.
func (r *rig) step(s *jobs.Supervisor) int {
	r.t.Helper()
	n, err := s.Tick(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	s.Wait()
	return n
}

type execState struct {
	status, category, message string
	retryAt                   *int64
}

func (r *rig) execution(jobID string, attempt int) (execState, bool) {
	r.t.Helper()
	var e execState
	var cat, msg *string
	err := pgtest.Connect(r.t, r.db).QueryRow(context.Background(),
		`SELECT status, error_category, error_message, retry_at FROM job_executions WHERE job_id = $1 AND attempt = $2`, jobID, attempt).
		Scan(&e.status, &cat, &msg, &e.retryAt)
	if err != nil {
		return execState{}, false
	}
	if cat != nil {
		e.category = *cat
	}
	if msg != nil {
		e.message = *msg
	}
	return e, true
}

func (r *rig) deadLetters() []redis.XMessage {
	r.t.Helper()
	m, err := r.ns.Client.XRange(context.Background(), r.keys.DeadLetter(), "-", "+").Result()
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

func (r *rig) delayedCount() int64 {
	r.t.Helper()
	n, err := r.ns.Client.ZCard(context.Background(), r.keys.Delayed()).Result()
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func ok(context.Context, jobs.JobContext, job.Envelope) error { return nil }

// controlledTimer lets a test fire a timer by its duration; any other timer never fires.
type controlledTimer struct {
	mu sync.Mutex
	ch map[time.Duration]chan struct{}
}

func newControlledTimer() *controlledTimer {
	return &controlledTimer{ch: map[time.Duration]chan struct{}{}}
}

func (c *controlledTimer) channel(d time.Duration) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch[d] == nil {
		c.ch[d] = make(chan struct{})
	}
	return c.ch[d]
}

func (c *controlledTimer) New(d time.Duration) (<-chan struct{}, func()) {
	return c.channel(d), func() {}
}

func (c *controlledTimer) Fire(d time.Duration) { close(c.channel(d)) }

// --- the happy path and the idempotency guard ----------------------------------------------

func TestAJobRunsOnceWithItsIdentityAndIsAcknowledgedOnlyAfterItsResultIsStored(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	var seen jobs.JobContext
	var runningDuringHandler execState
	var depthDuringHandler int64
	h := func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
		calls.Add(1)
		seen = jc
		runningDuringHandler, _ = r.execution(env.JobID, int(env.Attempt))
		depthDuringHandler = r.depth(jobs.Notifications)
		return nil
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "key-1", "TestJob", jobs.Notifications)
	if n := r.step(s); n != 1 {
		t.Fatalf("started %d", n)
	}
	if calls.Load() != 1 || seen.JobID != e.JobID || seen.CorrelationID != e.CorrelationID || seen.IdempotencyKey != "key-1" || seen.Attempt != 0 || seen.Clock == nil {
		t.Fatalf("calls %d context %+v", calls.Load(), seen)
	}
	if runningDuringHandler.status != "running" || depthDuringHandler != 1 {
		t.Fatalf("while the handler ran the attempt was %q and the message depth %d: it must be recorded running and still pending",
			runningDuringHandler.status, depthDuringHandler)
	}
	if got, _ := r.execution(e.JobID, 0); got.status != "succeeded" {
		t.Fatalf("%+v", got)
	}
	if d := r.depth(jobs.Notifications); d != 0 {
		t.Fatalf("the message was not acknowledged: depth %d", d)
	}
	if s := r.m.Snapshot(); s.Started != 1 || s.Succeeded != 1 || s.InFlight != 0 {
		t.Fatalf("%+v", s)
	}
	r.clk.Advance(time.Minute)
	if again := r.step(s); again != 0 || calls.Load() != 1 {
		t.Fatalf("an acknowledged message was delivered again")
	}
}

func TestADuplicateOfAnAlreadySucceededKeyIsSkippedAndAcknowledged(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	r.post(1, "same-key", "TestJob", jobs.Notifications)
	r.step(s)
	dup := r.post(2, "same-key", "TestJob", jobs.Notifications) // redelivered under another job id
	r.step(s)
	if calls.Load() != 1 {
		t.Fatalf("the handler ran %d times for one key", calls.Load())
	}
	if got, _ := r.execution(dup.JobID, 0); got.status != "skipped_duplicate" {
		t.Fatalf("%+v", got)
	}
	if d := r.depth(jobs.Notifications); d != 0 {
		t.Fatalf("depth %d", d)
	}
	if s := r.m.Snapshot(); s.SkippedDuplicate != 1 {
		t.Fatalf("%+v", s)
	}
}

// --- failures: retry, dead letter ------------------------------------------------------------

func TestATransientFailureIsRetriedAfterItsBackoffAndThenSucceeds(t *testing.T) {
	r := newRig(t)
	var attempts []uint32
	h := func(_ context.Context, jc jobs.JobContext, _ job.Envelope) error {
		attempts = append(attempts, jc.Attempt)
		if jc.Attempt == 0 {
			return fault.New(fault.TransientInfra, "upstream timed out")
		}
		return nil
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	first, _ := r.execution(e.JobID, 0)
	wantRetry := int64(r.clk.Now().Plus(time.Second)) // FixedJitter(1): the full base delay
	if first.status != "retry" || first.category != "TransientInfra" || first.message != "upstream timed out" || first.retryAt == nil || *first.retryAt != wantRetry {
		t.Fatalf("%+v want retry at %d", first, wantRetry)
	}
	if r.depth(jobs.Notifications) != 0 || r.delayedCount() != 1 {
		t.Fatalf("the message must be acknowledged and the retry stored: depth %d delayed %d", r.depth(jobs.Notifications), r.delayedCount())
	}
	if r.step(s) != 0 {
		t.Fatal("the retry ran before its time")
	}
	r.clk.Advance(time.Second)
	if r.step(s) != 1 {
		t.Fatal("the retry did not run when due")
	}
	if got, _ := r.execution(e.JobID, 1); got.status != "succeeded" {
		t.Fatalf("attempt 1: %+v", got)
	}
	if fmt.Sprint(attempts) != "[0 1]" || r.delayedCount() != 0 || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("attempts %v delayed %d depth %d", attempts, r.delayedCount(), r.depth(jobs.Notifications))
	}
	if s := r.m.Snapshot(); s.Retried != 1 || s.Succeeded != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestAJobThatKeepsFailingIsDeadLetteredAfterItsAttempts(t *testing.T) {
	r := newRig(t)
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		return fault.New(fault.TransientInfra, "still down")
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	for i := 0; i < 3; i++ { // DefaultMaxAttempts is 3
		r.step(s)
		r.clk.Advance(time.Minute)
	}
	r.step(s)
	for attempt, want := range []string{"retry", "retry", "dead_lettered"} {
		if got, _ := r.execution(e.JobID, attempt); got.status != want {
			t.Errorf("attempt %d: %q, want %q", attempt, got.status, want)
		}
	}
	dl := r.deadLetters()
	if len(dl) != 1 || dl[0].Values["reason"] != "attempts_exhausted" || dl[0].Values["queue"] != "jobs:notifications" {
		t.Fatalf("%+v", dl)
	}
	if r.depth(jobs.Notifications) != 0 || r.delayedCount() != 0 {
		t.Fatalf("depth %d delayed %d", r.depth(jobs.Notifications), r.delayedCount())
	}
}

func TestAPermanentFailureIsDeadLetteredAtOnceAndNeverEchoesTheErrorText(t *testing.T) {
	r := newRig(t)
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		return errors.New("token=sk-live-123 rejected") // an unclassified error carrying a secret
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	got, _ := r.execution(e.JobID, 0)
	if got.status != "dead_lettered" || strings.Contains(got.message, "sk-live") || got.message == "" {
		t.Fatalf("%+v", got)
	}
	if dl := r.deadLetters(); len(dl) != 1 || dl[0].Values["reason"] != "permanent_failure" {
		t.Fatalf("%+v", dl)
	}
}

func TestARateLimitHintSetsTheRetryDelay(t *testing.T) {
	r := newRig(t)
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		return fault.NewRateLimited(30*time.Second, "slow down")
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	got, _ := r.execution(e.JobID, 0)
	if got.status != "retry" || got.category != "RateLimited" || got.retryAt == nil || *got.retryAt != int64(r.clk.Now().Plus(30*time.Second)) {
		t.Fatalf("%+v", got)
	}
}

func TestMessagesThatCannotBeRunAreDeadLetteredWithAReason(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	ctx := context.Background()
	raw := func(payload string) {
		if err := r.ns.Client.XAdd(ctx, &redis.XAddArgs{Stream: r.keys.Stream(jobs.Notifications), Values: map[string]any{"data": payload}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	good := func(n int, jobType string, version int) string {
		return fmt.Sprintf(`{"job_id":%q,"job_type":%q,"schema_version":%d,"created_at":1,"scheduled_for":1,"attempt":0,"correlation_id":%q,"idempotency_key":"k%d","payload":{}}`,
			uuid(n), jobType, version, uuid(1000+n), n)
	}
	raw("not json at all")
	raw(good(2, "NoSuchJob", 1))
	raw(good(3, "TestJob", 99))
	r.step(s)
	if calls.Load() != 0 {
		t.Fatal("the handler ran for a message it cannot read")
	}
	var reasons []string
	for _, m := range r.deadLetters() {
		reasons = append(reasons, m.Values["reason"].(string))
	}
	sort.Strings(reasons) // each message runs on its own goroutine, so the order is not fixed
	if fmt.Sprint(reasons) != "[invalid_envelope unknown_job_type unsupported_schema]" {
		t.Fatalf("reasons %v", reasons)
	}
	if got, found := r.execution(uuid(2), 0); !found || got.status != "dead_lettered" || got.category != "Configuration" {
		t.Fatalf("unknown type: %+v %v", got, found)
	}
	if got, found := r.execution(uuid(3), 0); !found || got.status != "dead_lettered" || got.category != "UpstreamProtocol" {
		t.Fatalf("unsupported schema: %+v %v", got, found)
	}
	if r.depth(jobs.Notifications) != 0 {
		t.Fatalf("depth %d", r.depth(jobs.Notifications))
	}
}

func TestAPanickingHandlerIsContainedAndOtherJobsStillRun(t *testing.T) {
	r := newRig(t)
	var good atomic.Int32
	h := func(_ context.Context, jc jobs.JobContext, _ job.Envelope) error {
		if jc.IdempotencyKey == "boom" {
			panic("handler bug with secret-123")
		}
		good.Add(1)
		return nil
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{Concurrency: 4})))
	boom := r.post(1, "boom", "TestJob", jobs.Notifications)
	r.post(2, "fine", "TestJob", jobs.Notifications)
	r.step(s)
	if good.Load() != 1 {
		t.Fatal("a panic stopped the other job")
	}
	got, _ := r.execution(boom.JobID, 0)
	if got.status != "dead_lettered" || strings.Contains(got.message, "secret") {
		t.Fatalf("%+v", got)
	}
	if s := r.m.Snapshot(); s.Panics != 1 || s.InFlight != 0 {
		t.Fatalf("%+v", s)
	}
}

// --- deadlines, leases, concurrency -----------------------------------------------------------

func TestAHandlerPastItsDeadlineIsCancelledAwaitedAndRetried(t *testing.T) {
	r := newRig(t)
	timer := newControlledTimer()
	var exited atomic.Bool
	started := make(chan struct{})
	h := func(ctx context.Context, _ jobs.JobContext, _ job.Envelope) error {
		close(started)
		<-ctx.Done()
		exited.Store(true)
		return ctx.Err()
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{Timeout: 7 * time.Second})))
	s.SetTimer(timer.New)
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	if _, err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	timer.Fire(7 * time.Second)
	s.Wait()
	if !exited.Load() {
		t.Fatal("the outcome was recorded before the handler stopped: a retry could overlap it")
	}
	got, _ := r.execution(e.JobID, 0)
	if got.status != "retry" || got.category != "TransientInfra" || got.message != "handler timed out" {
		t.Fatalf("%+v", got)
	}
	if s := r.m.Snapshot(); s.Timeouts != 1 {
		t.Fatalf("%+v", s)
	}
}

type lostLeaser struct{ jobs.Leaser }

func (l lostLeaser) Acquire(ctx context.Context, name string, ttl time.Duration) (jobs.Lease, bool, error) {
	inner, ok, err := l.Leaser.Acquire(ctx, name, ttl)
	if !ok || err != nil {
		return inner, ok, err
	}
	return lostLease{inner}, true, nil
}

type lostLease struct{ jobs.Lease }

func (lostLease) Renew(context.Context, time.Duration) (bool, error) { return false, nil }

func TestALostLeaseStopsTheHandlerBeforeItsRetryCanStart(t *testing.T) {
	r := newRig(t)
	timer := newControlledTimer()
	var exited atomic.Bool
	started := make(chan struct{})
	h := func(ctx context.Context, _ jobs.JobContext, _ job.Envelope) error {
		close(started)
		<-ctx.Done()
		exited.Store(true)
		return ctx.Err()
	}
	s := jobs.NewSupervisor(r.exec, r.q, lostLeaser{r.lease}, r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})), r.cfg, r.deps())
	s.SetTimer(timer.New)
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	if _, err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	timer.Fire(r.cfg.LeaseTTL / 3) // the heartbeat: renewal says the lease is gone
	s.Wait()
	got, _ := r.execution(e.JobID, 0)
	if !exited.Load() || got.status != "retry" || got.message != "job lease lost" {
		t.Fatalf("exited %v %+v", exited.Load(), got)
	}
	if s := r.m.Snapshot(); s.LeaseLost != 1 {
		t.Fatalf("%+v", s)
	}
}

// A handler that ignores its context cannot be killed. The supervisor stops waiting after the
// grace, records the attempt and keeps the lease so the same key cannot run twice at once.
func TestAHandlerThatIgnoresCancellationKeepsItsLeaseAndDoesNotBlockTheWorker(t *testing.T) {
	r := newRig(t)
	timer := newControlledTimer()
	r.cfg.StopGrace = 3 * time.Second
	release := make(chan struct{})
	started := make(chan struct{})
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		close(started)
		<-release // ignores ctx
		return nil
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{Timeout: 7 * time.Second})))
	s.SetTimer(timer.New)
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	if _, err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	timer.Fire(7 * time.Second)
	timer.Fire(3 * time.Second) // the grace after the cancellation ends
	s.Wait()
	if got, _ := r.execution(e.JobID, 0); got.status != "retry" {
		t.Fatalf("%+v", got)
	}
	if exists, _ := r.ns.Client.Exists(context.Background(), r.keys.Lease("job:k")).Result(); exists != 1 {
		t.Fatal("the lease of a job whose handler is still running was released")
	}
	if s := r.m.Snapshot(); s.Leaked != 1 {
		t.Fatalf("%+v", s)
	}
	close(release)
}

func TestJobTypeAndGlobalConcurrencyAreBoundedAndWaitingJobsAreNotLost(t *testing.T) {
	r := newRig(t)
	r.cfg.GlobalConcurrency = 2
	var running, maxRunning atomic.Int32
	gate := make(chan struct{})
	var done atomic.Int32
	h := func(ctx context.Context, _ jobs.JobContext, _ job.Envelope) error {
		n := running.Add(1)
		for {
			m := maxRunning.Load()
			if n <= m || maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		<-gate
		running.Add(-1)
		done.Add(1)
		return nil
	}
	narrow := reg("Narrow", jobs.Notifications, h, jobs.Options{Concurrency: 1})
	wide := reg("Wide", jobs.Maintenance, h, jobs.Options{Concurrency: 8})
	s := r.supervisor(r.ready(narrow, wide))
	for i := 1; i <= 3; i++ {
		r.post(i, fmt.Sprintf("n%d", i), "Narrow", jobs.Notifications)
	}
	for i := 4; i <= 7; i++ {
		r.post(i, fmt.Sprintf("w%d", i), "Wide", jobs.Maintenance)
	}
	ctx := context.Background()
	for pass := 0; pass < 40 && done.Load() < 7; pass++ {
		spawned, err := s.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for running.Load() < int32(spawned) { // every job started by this pass reaches its gate
			runtime.Gosched()
		}
		for i, k := int32(0), running.Load(); i < k; i++ { // release exactly the jobs now running
			gate <- struct{}{}
		}
		s.Wait()
		r.clk.Advance(time.Second)
	}
	if done.Load() != 7 {
		t.Fatalf("%d of 7 jobs finished: a waiting job was lost", done.Load())
	}
	if maxRunning.Load() > 2 || r.m.Snapshot().MaxInFlight > 2 {
		t.Fatalf("at most %d jobs ran at once (metric %d), the global limit is 2", maxRunning.Load(), r.m.Snapshot().MaxInFlight)
	}
}

func TestAKeyHeldByAnotherWorkerLeavesTheMessagePendingUntilTheLeaseIsFree(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	other, held, err := r.lease.Acquire(context.Background(), "job:k", time.Minute)
	if err != nil || !held {
		t.Fatalf("%v %v", held, err)
	}
	r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	if calls.Load() != 0 || r.depth(jobs.Notifications) != 1 {
		t.Fatalf("calls %d depth %d: the job must wait while its key is leased", calls.Load(), r.depth(jobs.Notifications))
	}
	if _, err := other.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Minute) // time for the next reclaim pass
	r.step(s)
	if calls.Load() != 1 || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("calls %d depth %d", calls.Load(), r.depth(jobs.Notifications))
	}
}

func TestAMessageDeliveredTooOftenIsDeadLetteredWithoutRunning(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	ctx := context.Background()
	if _, err := r.q.Read(ctx, jobs.Notifications, "crashing-worker", 1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ { // each reclaim by a worker that then dies counts as a delivery
		if _, err := r.q.Reclaim(ctx, jobs.Notifications, "crashing-worker", 0, "0-0", 10); err != nil {
			t.Fatal(err)
		}
	}
	r.step(s) // the supervisor's own reclaim is delivery 9: more than 2 * 3 attempts
	if calls.Load() != 0 {
		t.Fatal("the handler ran for a message past the redelivery limit")
	}
	if got, _ := r.execution(e.JobID, 0); got.status != "dead_lettered" {
		t.Fatalf("%+v", got)
	}
	if dl := r.deadLetters(); len(dl) != 1 || dl[0].Values["reason"] != "redelivery_limit" {
		t.Fatalf("%+v", dl)
	}
	if s := r.m.Snapshot(); s.RedeliveryLimit != 1 {
		t.Fatalf("%+v", s)
	}
}

// --- crashes and lost acknowledgements ---------------------------------------------------------

type failingExecutions struct {
	jobs.Executions
	failFinish atomic.Int32
}

func (f *failingExecutions) Finish(ctx context.Context, id string, attempt uint32, o jobs.Outcome, now clock.Millis) error {
	if f.failFinish.Add(-1) >= 0 {
		return errors.New("simulated crash before the result was stored")
	}
	return f.Executions.Finish(ctx, id, attempt, o, now)
}

func TestAResultThatCannotBeStoredLeavesTheMessagePendingSoItRunsAgain(t *testing.T) {
	r := newRig(t)
	fe := &failingExecutions{Executions: r.exec}
	fe.failFinish.Store(1)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := jobs.NewSupervisor(fe, r.q, r.lease, r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})), r.cfg, r.deps())
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	if r.depth(jobs.Notifications) != 1 {
		t.Fatalf("the message was acknowledged although its result was not stored (depth %d)", r.depth(jobs.Notifications))
	}
	if got, _ := r.execution(e.JobID, 0); got.status != "running" {
		t.Fatalf("%+v", got)
	}
	r.clk.Advance(time.Minute)
	r.step(s)
	if got, _ := r.execution(e.JobID, 0); got.status != "succeeded" || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("%+v depth %d", got, r.depth(jobs.Notifications))
	}
	if calls.Load() != 2 {
		t.Fatalf("handler calls %d: delivery is at least once, so a lost result means one repeat", calls.Load())
	}
}

type ackLoser struct{ jobs.Transport }

func (ackLoser) Ack(context.Context, jobs.Delivery) error {
	return errors.New("simulated lost acknowledgement")
}

func TestALostAcknowledgementIsAbsorbedByTheIdempotencyGuard(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	ready := r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{}))
	lossy := jobs.NewSupervisor(r.exec, ackLoser{r.q}, r.lease, ready, r.cfg, r.deps())
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(lossy)
	if r.depth(jobs.Notifications) != 1 {
		t.Fatal("the lost ack removed the message")
	}
	r.clk.Advance(time.Minute)
	healthy := r.supervisor(ready)
	r.step(healthy) // reclaims the message, finds the key succeeded, acknowledges it
	if calls.Load() != 1 {
		t.Fatalf("the effect ran %d times after a lost acknowledgement", calls.Load())
	}
	if r.depth(jobs.Notifications) != 0 {
		t.Fatalf("depth %d", r.depth(jobs.Notifications))
	}
	if got, _ := r.execution(e.JobID, 0); got.status != "succeeded" {
		t.Fatalf("the success was overwritten: %+v", got)
	}
}

func TestAStartAfterACrashClosesTheDeadWorkersAttemptsAndRecoversItsMessage(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	// A worker read the message, recorded the attempt as running and died.
	if _, err := r.q.Read(ctx, jobs.Notifications, "worker", 1); err != nil {
		t.Fatal(err)
	}
	if err := r.exec.Start(ctx, e, r.clk.Now()); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Hour) // far beyond the longest timeout plus the lease
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	n, err := s.RecoverAbandoned(ctx)
	if err != nil || n != 1 {
		t.Fatalf("abandoned %d err %v", n, err)
	}
	if got, _ := r.execution(e.JobID, 0); got.status != "failed" || got.category != "Abandoned" {
		t.Fatalf("%+v", got)
	}
	r.step(s)
	if got, _ := r.execution(e.JobID, 0); got.status != "succeeded" || calls.Load() != 1 || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("%+v calls %d depth %d", got, calls.Load(), r.depth(jobs.Notifications))
	}
}

func TestAnAttemptThatMayStillBeRunningIsNotAbandonedAtStart(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	e := envelope(1, "k", "TestJob")
	if err := r.exec.Start(ctx, e, r.clk.Now()); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Second)
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, ok, jobs.Options{})))
	if n, err := s.RecoverAbandoned(ctx); err != nil || n != 0 {
		t.Fatalf("closed %d attempts that another instance may still be running (err %v)", n, err)
	}
}

func TestShutdownLetsRunningJobsFinishThenCancelsThemAfterTheGrace(t *testing.T) {
	r := newRig(t)
	timer := newControlledTimer()
	started := make(chan struct{})
	var cancelled atomic.Bool
	h := func(ctx context.Context, _ jobs.JobContext, _ job.Envelope) error {
		close(started)
		<-ctx.Done()
		cancelled.Store(true)
		return ctx.Err()
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	s.SetTimer(timer.New)
	s.SetPacer(func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
			return nil
		}
	})
	r.post(1, "k", "TestJob", jobs.Notifications)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, 5*time.Second) }()
	<-started
	stop() // shutdown requested: the job is still running
	select {
	case err := <-done:
		t.Fatalf("Run returned (%v) before the grace ended while a job ran", err)
	default:
	}
	if cancelled.Load() {
		t.Fatal("the job was cancelled before the grace ended")
	}
	timer.Fire(5 * time.Second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !cancelled.Load() {
		t.Fatal("the job was not cancelled when the grace ended")
	}
}

// The whole path: a business write announces a job, the dispatcher publishes it, the supervisor
// runs it.
func TestEndToEndFromTheOutboxToAFinishedJob(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { calls.Add(1); return nil }
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})))
	id := r.enqueue(1, "e2e", jobs.Notifications)
	// enqueue() wrote a "TestJob" envelope through the outbox; run the pipeline.
	if rep, err := r.dispatcher().Tick(context.Background()); err != nil || rep.Published != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	r.step(s)
	if status, _, _ := r.outboxStatus(id); status != "published" || calls.Load() != 1 {
		t.Fatalf("outbox %s calls %d", status, calls.Load())
	}
	if got, _ := r.execution(uuid(1), 0); got.status != "succeeded" {
		t.Fatalf("%+v", got)
	}
}

// --- review follow-ups ------------------------------------------------------------------------

type deadLetterLoser struct {
	jobs.Transport
	fail atomic.Int32
}

func (d *deadLetterLoser) DeadLetter(ctx context.Context, del jobs.Delivery, reason string, maxLen int64) error {
	if d.fail.Add(-1) >= 0 {
		return errors.New("simulated failure to copy the dead letter")
	}
	return d.Transport.DeadLetter(ctx, del, reason, maxLen)
}

func TestARedeliveredAttemptWhoseRetryWasAlreadyRecordedIsAcknowledgedWithoutRunningAgain(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		calls.Add(1)
		return fault.New(fault.TransientInfra, "try later")
	}
	ready := r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{}))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(jobs.NewSupervisor(r.exec, ackLoser{r.q}, r.lease, ready, r.cfg, r.deps())) // retry recorded, ack lost
	before, _ := r.execution(e.JobID, 0)
	if before.status != "retry" || before.retryAt == nil || r.delayedCount() != 1 || r.depth(jobs.Notifications) != 1 {
		t.Fatalf("setup: %+v delayed %d depth %d", before, r.delayedCount(), r.depth(jobs.Notifications))
	}
	r.step(r.supervisor(ready)) // the old delivery comes back; the retry is not due yet
	if calls.Load() != 1 {
		t.Fatalf("the handler ran %d times: a recorded attempt must not run again", calls.Load())
	}
	after, _ := r.execution(e.JobID, 0)
	if after.status != "retry" || *after.retryAt != *before.retryAt {
		t.Fatalf("the recorded retry changed: %+v -> %+v", before, after)
	}
	if r.depth(jobs.Notifications) != 0 || r.delayedCount() != 1 {
		t.Fatalf("depth %d delayed %d: the old delivery should be acknowledged and the retry kept", r.depth(jobs.Notifications), r.delayedCount())
	}
}

func TestARedeliveredAttemptThatWasDeadLetteredFinishesItsCleanupWithoutRunningAgain(t *testing.T) {
	r := newRig(t)
	var calls atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		calls.Add(1)
		return fault.New(fault.PermanentInfra, "never works")
	}
	ready := r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{}))
	lossy := &deadLetterLoser{Transport: r.q}
	lossy.fail.Store(1)
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(jobs.NewSupervisor(r.exec, lossy, r.lease, ready, r.cfg, r.deps()))
	if got, _ := r.execution(e.JobID, 0); got.status != "dead_lettered" || r.depth(jobs.Notifications) != 1 || len(r.deadLetters()) != 0 {
		t.Fatalf("setup: %+v depth %d dead letters %d", got, r.depth(jobs.Notifications), len(r.deadLetters()))
	}
	r.clk.Advance(time.Minute)
	r.step(r.supervisor(ready))
	if calls.Load() != 1 {
		t.Fatalf("the handler ran %d times for an attempt already decided", calls.Load())
	}
	if r.depth(jobs.Notifications) != 0 || len(r.deadLetters()) != 1 {
		t.Fatalf("depth %d dead letters %d", r.depth(jobs.Notifications), len(r.deadLetters()))
	}
}

func TestARejectedMessageIsRecordedBeforeItLeavesTheStream(t *testing.T) {
	r := newRig(t)
	fe := &failingExecutions{Executions: r.exec}
	fe.failFinish.Store(1)
	ready := r.ready(reg("TestJob", jobs.Notifications, ok, jobs.Options{}))
	r.post(2, "k", "NoSuchJob", jobs.Notifications)
	r.step(jobs.NewSupervisor(fe, r.q, r.lease, ready, r.cfg, r.deps()))
	if r.depth(jobs.Notifications) != 1 || len(r.deadLetters()) != 0 {
		t.Fatalf("depth %d dead letters %d: the message left Redis although its result was not stored", r.depth(jobs.Notifications), len(r.deadLetters()))
	}
	r.clk.Advance(time.Minute)
	r.step(r.supervisor(ready))
	if got, found := r.execution(uuid(2), 0); !found || got.status != "dead_lettered" || len(r.deadLetters()) != 1 || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("%+v %v dead letters %d depth %d", got, found, len(r.deadLetters()), r.depth(jobs.Notifications))
	}
}

func TestShutdownDoesNotWaitOutTheTimeoutOfAHandlerThatIgnoresCancellation(t *testing.T) {
	r := newRig(t)
	timer := newControlledTimer()
	r.cfg.StopGrace = 3 * time.Second
	release := make(chan struct{})
	started := make(chan struct{})
	h := func(context.Context, jobs.JobContext, job.Envelope) error {
		close(started)
		<-release // ignores ctx
		return nil
	}
	s := r.supervisor(r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{Timeout: 7 * time.Second})))
	s.SetTimer(timer.New)
	s.SetPacer(func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
			return nil
		}
	})
	r.post(1, "k", "TestJob", jobs.Notifications)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, 5*time.Second) }()
	<-started
	stop()
	timer.Fire(5 * time.Second) // the shutdown grace ends; the 7 s handler timeout never fires
	timer.Fire(3 * time.Second) // the bounded wait after cancellation
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept waiting for the handler's own timeout after the shutdown grace ended")
	}
	if s := r.m.Snapshot(); s.Leaked != 1 {
		t.Fatalf("%+v", s)
	}
	close(release)
}

func TestABusyQueueDoesNotKeepTheOtherQueuesUnreadPassAfterPass(t *testing.T) {
	r := newRig(t)
	var busy, other atomic.Int32
	hb := func(context.Context, jobs.JobContext, job.Envelope) error { busy.Add(1); return nil }
	ho := func(context.Context, jobs.JobContext, job.Envelope) error { other.Add(1); return nil }
	s := r.supervisor(r.ready(
		reg("Busy", jobs.MarketOrders, hb, jobs.Options{Concurrency: 16}),
		reg("Other", jobs.Notifications, ho, jobs.Options{Concurrency: 16})))
	for i := 1; i <= 40; i++ {
		r.post(i, fmt.Sprintf("b%d", i), "Busy", jobs.MarketOrders)
	}
	r.post(100, "o1", "Other", jobs.Notifications)
	r.step(s)
	r.step(s)
	if other.Load() != 1 {
		t.Fatalf("after two passes the quiet queue's job had not run (busy ran %d): the first queue starved it", busy.Load())
	}
}

// A backlog of a job type with a small concurrency limit used to be read faster than it could be
// held; what did not fit was let go and stayed pending until ReclaimIdle (two minutes in service)
// had passed, so a burst drained in slow waves (G06.4). Reading stops while the queue's waiting
// room is full, so the backlog drains pass after pass with no waiting on the reclaim interval.
func TestABacklogBeyondTheWaitingRoomDrainsWithoutWaitingForTheReclaimInterval(t *testing.T) {
	r := newRig(t)
	r.cfg.ReclaimIdle = time.Hour // nothing becomes reclaimable during the test
	r.cfg.GlobalConcurrency = 16
	var done atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { done.Add(1); return nil }
	s := r.supervisor(r.ready(reg("Slow", jobs.Notifications, h, jobs.Options{Concurrency: 1})))
	const total = 300
	for i := 1; i <= total; i++ {
		r.post(i, fmt.Sprintf("k%d", i), "Slow", jobs.Notifications)
	}
	for pass := 0; pass < 2*total && done.Load() < total; pass++ {
		r.step(s)
	}
	if got := done.Load(); got != total {
		t.Fatalf("%d of %d jobs ran; the rest were let go and wait for the reclaim interval (depth %d)", got, total, r.depth(jobs.Notifications))
	}
}

// A restart found the abandoned messages of a crashed worker and reclaimed one page of them per
// reclaim interval, so a long list took hours (G06.4). A sweep that has not reached the end of the
// pending list goes on at the next pass.
func TestAbandonedMessagesAreReclaimedPageAfterPageWithoutWaitingForTheNextInterval(t *testing.T) {
	r := newRig(t)
	r.cfg.ReclaimIdle = 0
	var done atomic.Int32
	h := func(context.Context, jobs.JobContext, job.Envelope) error { done.Add(1); return nil }
	s := r.supervisor(r.ready(reg("T", jobs.Notifications, h, jobs.Options{Concurrency: 16})))
	const total = 100
	for i := 1; i <= total; i++ {
		r.post(i, fmt.Sprintf("k%d", i), "T", jobs.Notifications)
	}
	if _, err := r.q.Read(context.Background(), jobs.Notifications, "worker", total); err != nil { // a worker took them all and died
		t.Fatal(err)
	}
	// The clock never moves: only the sweep itself may bring the next page.
	for pass := 0; pass < 20 && done.Load() < total; pass++ {
		r.step(s)
	}
	if got := done.Load(); got != total {
		t.Fatalf("%d of %d abandoned messages were reclaimed in 20 passes with no time passing", got, total)
	}
}
