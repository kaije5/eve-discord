package jobs_test

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

// These tests are the recovery matrix of G02.6. Each one builds a deployment on a real PostgreSQL
// database and Redis namespace, injects one fault at a named point of the job path, brings up a
// second worker or deployment over the same durable state, and checks the end state:
//
//   - every job has exactly one succeeded execution (the idempotency guard held),
//   - nothing is left pending in the outbox, a stream, the delayed set or the dead letters,
//   - the effect ledger shows no effect repeated after its result was stored.
//
// A "kill" is modelled by stores that stop working at the chosen point and by never touching the
// dead worker again. Delivery is at least once, so a job whose result was not stored may run its
// effect again; a job whose result was stored never does.

// wide lets a job type run several jobs at once, so one polling pass starts them all.
var wide = jobs.Options{Concurrency: 8}

// ledger counts the effect of each job, standing in for the side effect a real handler has.
type ledger struct {
	mu   sync.Mutex
	runs map[string]int
}

func newLedger() *ledger { return &ledger{runs: map[string]int{}} }

func (l *ledger) count(key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.runs[key]
}

// handler records the effect; failFirst makes the listed keys fail transiently on their first run.
func (l *ledger) handler(failFirst ...string) jobs.Handler {
	return func(_ context.Context, _ jobs.JobContext, env job.Envelope) error {
		l.mu.Lock()
		l.runs[env.IdempotencyKey]++
		n := l.runs[env.IdempotencyKey]
		l.mu.Unlock()
		for _, k := range failFirst {
			if k == env.IdempotencyKey && n == 1 {
				return fault.New(fault.TransientInfra, "first attempt fails")
			}
		}
		return nil
	}
}

// diesHolding is a leaser whose leases are never released: the worker died holding them.
type diesHolding struct{ jobs.Leaser }

func (d diesHolding) Acquire(ctx context.Context, name string, ttl time.Duration) (jobs.Lease, bool, error) {
	l, held, err := d.Leaser.Acquire(ctx, name, ttl)
	return heldForever{l}, held, err
}

type heldForever struct{ jobs.Lease }

func (heldForever) Release(context.Context) (bool, error) { return false, nil }

// enqueueAs writes an outbox row of a given job type, as a business transaction would.
func (r *rig) enqueueAs(n int, key, jobType string, q jobs.Queue) int64 {
	r.t.Helper()
	id, err := pgstore.Enqueue(context.Background(), r.pool, "event.test", q, envelope(n, key, jobType), r.clk.Now(), r.clk.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

// expireLease removes a job lease the way its TTL running out would.
func (r *rig) expireLease(key string) {
	r.t.Helper()
	if err := r.ns.Client.Del(context.Background(), r.keys.Lease("job:"+key)).Err(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) leaseHeld(key string) bool {
	r.t.Helper()
	n, err := r.ns.Client.Exists(context.Background(), r.keys.Lease("job:"+key)).Result()
	if err != nil {
		r.t.Fatal(err)
	}
	return n == 1
}

func (r *rig) succeededRows(key string) int {
	r.t.Helper()
	var n int
	if err := pgtest.Connect(r.t, r.db).QueryRow(context.Background(),
		`SELECT count(*) FROM job_executions WHERE idempotency_key = $1 AND status = 'succeeded'`, key).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// assertSettled is the end state every scenario must reach.
func (r *rig) assertSettled(keys ...string) {
	r.t.Helper()
	for _, k := range keys {
		if n := r.succeededRows(k); n != 1 {
			r.t.Errorf("key %s has %d succeeded executions, want exactly 1", k, n)
		}
	}
	if n, err := r.out.PendingCount(context.Background()); err != nil || n != 0 {
		r.t.Errorf("outbox pending %d (%v)", n, err)
	}
	for _, q := range jobs.AllQueues {
		if d := r.depth(q); d != 0 {
			r.t.Errorf("queue %s still holds %d messages", q, d)
		}
	}
	if d := r.delayedCount(); d != 0 {
		r.t.Errorf("%d delayed jobs left", d)
	}
	if dl := r.deadLetters(); len(dl) != 0 {
		r.t.Errorf("%d dead letters", len(dl))
	}
}

func (r *rig) publishAll() {
	r.t.Helper()
	if _, err := r.dispatcher().Tick(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

func TestAWorkerKilledBeforeItsResultIsStoredIsReplacedAfterItsLeaseExpiresAndRunsTheEffectAgain(t *testing.T) {
	r := newRig(t)
	led := newLedger()
	ready := r.ready(reg("TestJob", jobs.Notifications, led.handler(), wide))
	keys := []string{"k1", "k2", "k3"}
	for i, k := range keys {
		r.enqueue(i+1, k, jobs.Notifications)
	}
	r.publishAll()

	// Worker A runs the effects, then dies before any result reaches PostgreSQL, still holding
	// its leases.
	dying := &failingExecutions{Executions: r.exec}
	dying.failFinish.Store(100)
	a := jobs.NewSupervisor(dying, r.q, diesHolding{r.lease}, ready, r.cfg, r.deps())
	r.step(a)
	for _, k := range keys {
		if led.count(k) != 1 || !r.leaseHeld(k) {
			t.Fatalf("%s: effects %d, lease held %v", k, led.count(k), r.leaseHeld(k))
		}
	}

	// Worker B starts at once. The dead worker's leases still stand, so B must not run the jobs.
	b := r.supervisor(ready)
	r.step(b)
	for _, k := range keys {
		if led.count(k) != 1 {
			t.Fatalf("%s ran %d times while its lease was held", k, led.count(k))
		}
	}

	// The leases expire and time passes. B closes the dead worker's attempts and takes the work.
	for _, k := range keys {
		r.expireLease(k)
	}
	r.clk.Advance(time.Hour)
	if n, err := b.RecoverAbandoned(context.Background()); err != nil || n != int64(len(keys)) {
		t.Fatalf("abandoned %d (%v)", n, err)
	}
	r.step(b)
	for _, k := range keys {
		if led.count(k) != 2 {
			t.Fatalf("%s: effects %d; a result that was never stored means exactly one repeat", k, led.count(k))
		}
	}
	r.assertSettled(keys...)
}

func TestAWorkerKilledAfterItsResultWasStoredNeverRepeatsTheEffect(t *testing.T) {
	r := newRig(t)
	led := newLedger()
	ready := r.ready(reg("TestJob", jobs.Notifications, led.handler(), wide))
	keys := []string{"k1", "k2"}
	for i, k := range keys {
		r.enqueue(i+1, k, jobs.Notifications)
	}
	r.publishAll()

	// A stored the results and died before it could acknowledge: the messages stay pending and
	// the leases stay held.
	a := jobs.NewSupervisor(r.exec, ackLoser{r.q}, diesHolding{r.lease}, ready, r.cfg, r.deps())
	r.step(a)
	if r.depth(jobs.Notifications) != 2 {
		t.Fatalf("depth %d: the ack was meant to be lost", r.depth(jobs.Notifications))
	}

	r.clk.Advance(time.Minute)
	b := r.supervisor(ready)
	r.step(b)
	for _, k := range keys {
		if led.count(k) != 1 {
			t.Fatalf("%s: the effect ran %d times after its result was stored", k, led.count(k))
		}
	}
	r.assertSettled(keys...)
}

func TestARedisThatLostEverythingIsRepairedFromPostgresWithoutRepeatingFinishedWork(t *testing.T) {
	r := newRig(t)
	led := newLedger()
	// A runs only "TestJob"; the second type waits in a queue A does not read.
	early := r.ready(reg("TestJob", jobs.Notifications, led.handler("k4"), wide))
	all := r.ready(
		reg("TestJob", jobs.Notifications, led.handler("k4"), wide),
		reg("Late", jobs.AuthRefresh, led.handler(), wide))
	ctx := context.Background()

	r.enqueue(1, "k1", jobs.Notifications) // will finish
	r.enqueue(4, "k4", jobs.Notifications) // will fail once and wait for its retry
	r.publishAll()
	a := r.supervisor(early)
	r.step(a)
	if r.delayedCount() != 1 {
		t.Fatalf("delayed %d: the failed job should wait in the delayed set", r.delayedCount())
	}
	r.enqueueAs(2, "k2", "Late", jobs.AuthRefresh) // published, not yet run
	r.publishAll()
	r.enqueueAs(3, "k3", "Late", jobs.AuthRefresh) // still only in the outbox
	if r.depth(jobs.AuthRefresh) != 1 {
		t.Fatalf("auth refresh depth %d", r.depth(jobs.AuthRefresh))
	}

	// The queue server loses all its data.
	r.ns.Wipe(ctx)
	if err := r.q.EnsureGroups(ctx); err != nil {
		t.Fatal(err)
	}

	d := r.dispatcher()
	n, err := d.Reconcile(ctx)
	if err != nil || n != 2 {
		t.Fatalf("reconcile reset %d rows (%v): want the in-flight job and the waiting retry, not the finished one", n, err)
	}
	r.publishAll() // k2 and k3 go out; k4 is not due yet
	if r.depth(jobs.AuthRefresh) != 2 || r.depth(jobs.Notifications) != 0 {
		t.Fatalf("depths %d / %d", r.depth(jobs.AuthRefresh), r.depth(jobs.Notifications))
	}
	b := r.supervisor(all)
	r.step(b)
	r.clk.Advance(time.Minute) // the persisted retry time passes
	r.publishAll()
	r.step(b)

	for k, want := range map[string]int{"k1": 1, "k2": 1, "k3": 1, "k4": 2} {
		if led.count(k) != want {
			t.Errorf("%s ran %d times, want %d", k, led.count(k), want)
		}
	}
	r.assertSettled("k1", "k2", "k3", "k4")
}

// A restored database, a fresh Redis namespace (as docs/operations/backup-restore.md prescribes)
// and a new deployment recover the work the old one left, each job once.
func TestARestoredDatabaseWithAFreshRedisRecoversTheWorkOnce(t *testing.T) {
	src := newRig(t)
	led := newLedger()
	early := src.ready(reg("TestJob", jobs.Notifications, led.handler("k4"), wide))
	src.enqueue(1, "k1", jobs.Notifications)
	src.enqueue(4, "k4", jobs.Notifications)
	src.publishAll()
	src.step(src.supervisor(early)) // k1 succeeds, k4 fails and waits
	src.enqueueAs(2, "k2", "Late", jobs.AuthRefresh)
	src.publishAll()                                 // published, never run
	src.enqueueAs(3, "k3", "Late", jobs.AuthRefresh) // never published

	// The backup: a copy of the database as it stands, taken while the application is stopped.
	src.pool.Close()
	admin := pgtest.Admin(t)
	ctx := context.Background()
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, src.db.Name); err != nil {
		t.Fatal(err)
	}
	restored := pgtest.Database{Name: src.db.Name + "_restored"}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+restored.Name+` TEMPLATE `+src.db.Name); err != nil {
		t.Fatalf("copy the database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pgtest.Admin(t).Exec(context.Background(), `DROP DATABASE IF EXISTS `+restored.Name+` WITH (FORCE)`)
	})
	restored.URL = replaceDatabase(t, src.db.URL, src.db.Name, restored.Name)

	// The new deployment: the restored database, a Redis namespace that has never been used.
	dst := newRigOn(t, restored, redistest.New(t))
	dst.clk.Set(src.clk.Now())
	all := dst.ready(
		reg("TestJob", jobs.Notifications, led.handler("k4"), wide),
		reg("Late", jobs.AuthRefresh, led.handler(), wide))
	d := dst.dispatcher()
	if n, err := d.Reconcile(ctx); err != nil || n != 2 {
		t.Fatalf("reconcile reset %d rows (%v)", n, err)
	}
	w := dst.supervisor(all)
	if n, err := w.RecoverAbandoned(ctx); err != nil || n != 0 {
		t.Fatalf("abandoned %d (%v)", n, err)
	}
	dst.publishAll()
	dst.step(w)
	dst.clk.Advance(time.Minute)
	dst.publishAll()
	dst.step(w)

	for k, want := range map[string]int{"k1": 1, "k2": 1, "k3": 1, "k4": 2} {
		if led.count(k) != want {
			t.Errorf("%s ran %d times, want %d", k, led.count(k), want)
		}
	}
	dst.assertSettled("k1", "k2", "k3", "k4")
}

func TestReplayingTheWholeOutboxAgainAfterEverythingFinishedRepeatsNothing(t *testing.T) {
	r := newRig(t)
	led := newLedger()
	ready := r.ready(reg("TestJob", jobs.Notifications, led.handler(), wide))
	keys := []string{"k1", "k2", "k3"}
	for i, k := range keys {
		r.enqueue(i+1, k, jobs.Notifications)
	}
	r.publishAll()
	w := r.supervisor(ready)
	r.step(w)
	r.assertSettled(keys...)

	// An operator marks every published row pending again (or the same events are re-sent).
	if _, err := pgtest.Connect(t, r.db).Exec(context.Background(), `UPDATE outbox SET status = 'pending', published_at = NULL`); err != nil {
		t.Fatal(err)
	}
	for i, k := range keys {
		if _, err := pgstore.Enqueue(context.Background(), r.pool, "event.test", jobs.Notifications, envelope(i+1, k, "TestJob"), r.clk.Now(), r.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	r.publishAll()
	r.step(w)
	for _, k := range keys {
		if led.count(k) != 1 {
			t.Fatalf("%s ran %d times after a replay", k, led.count(k))
		}
	}
	r.assertSettled(keys...)
}

func TestAnUnrecoverableRedisOutageLeavesTheWorkInPostgresForTheNextStart(t *testing.T) {
	r := newRig(t)
	r.enqueue(1, "k1", jobs.Notifications)
	down := errors.New("redis is down")
	d := jobs.NewDispatcher(r.out, downTransport{r.q, down}, r.cfg, r.deps())
	if rep, err := d.Tick(context.Background()); err != nil || rep.Failed != 1 || rep.Published != 0 {
		t.Fatalf("%+v %v: a publish into a dead Redis must be reported as failed and published nothing", rep, err)
	}
	if n, err := r.out.PendingCount(context.Background()); err != nil || n != 1 {
		t.Fatalf("pending %d (%v): the event must stay in PostgreSQL", n, err)
	}
	r.clk.Advance(time.Minute) // the back-off passes; Redis is back
	led := newLedger()
	r.publishAll()
	r.step(r.supervisor(r.ready(reg("TestJob", jobs.Notifications, led.handler(), wide))))
	if led.count("k1") != 1 {
		t.Fatalf("effects %d", led.count("k1"))
	}
	r.assertSettled("k1")
}

type downTransport struct {
	jobs.Transport
	err error
}

func (d downTransport) Publish(context.Context, jobs.Queue, job.Envelope) error { return d.err }

// replaceDatabase returns raw with the database name in its path replaced.
func replaceDatabase(t *testing.T, raw, from, to string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Path != "/"+from {
		t.Fatalf("unexpected database URL shape (%v)", err)
	}
	u.Path = "/" + to
	return u.String()
}
