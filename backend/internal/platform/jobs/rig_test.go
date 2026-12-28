package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/redisq"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

// rig is a real PostgreSQL database and Redis namespace with the adapters on top, and a manual
// clock. Nothing sleeps: time moves when a test advances the clock.
type rig struct {
	t     *testing.T
	db    pgtest.Database
	pool  *pg.Pool
	out   *pgstore.Outbox
	exec  *pgstore.Executions
	sched *pgstore.Schedules
	ns    redistest.Namespace
	keys  jobs.Keys
	q     *redisq.Queues
	lease *redisq.Leases
	clk   *clock.Manual
	cfg   jobs.Config
	m     *jobs.Metrics
	ids   *seqIDs
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigOn(t, pgtest.Migrated(t), redistest.New(t))
}

// newRigOn builds the rig over a given database and Redis namespace, so a test can stand up a
// second deployment over a restored copy.
func newRigOn(t *testing.T, db pgtest.Database, ns redistest.Namespace) *rig {
	t.Helper()
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	rc, err := redisx.Open(context.Background(), redisx.Config{URL: secret.New(ns.URL)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	keys, err := jobs.NewKeys(ns.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, db: db, pool: pool, out: pgstore.NewOutbox(pool), exec: pgstore.NewExecutions(pool), sched: pgstore.NewSchedules(pool),
		ns: ns, keys: keys, q: redisq.NewQueues(rc.Redis(), keys), lease: redisq.NewLeases(rc.Redis(), keys),
		clk: clock.NewManual(1_800_000_000_000), m: jobs.NewMetrics(), ids: &seqIDs{}}
	r.cfg = jobs.DefaultConfig()
	r.cfg.BackpressureLimit = 5
	r.cfg.RetryBase, r.cfg.RetryMax, r.cfg.DefaultMaxAttempts = time.Second, time.Minute, 3
	r.cfg.OutboxBatch = 10
	r.cfg.ReclaimIdle = 0 // a pending message is reclaimable at once: tests simulate time with the clock, not with waits
	if err := r.q.EnsureGroups(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) deps() jobs.Deps {
	return jobs.Deps{Clock: r.clk, Jitter: jobs.FixedJitter(1), IDs: r.ids, Metrics: r.m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// seqIDs hands out predictable UUIDs.
type seqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *seqIDs) New() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("00000000-0000-4000-9000-%012d", s.n)
}

func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func envelope(n int, key, jobType string) job.Envelope {
	return job.Envelope{JobID: uuid(n), JobType: jobType, SchemaVersion: 1, CreatedAt: 1, ScheduledFor: 1,
		CorrelationID: uuid(1000 + n), IdempotencyKey: key, Payload: json.RawMessage(`{"n":1}`)}
}

// enqueue writes an outbox row the way a business transaction would.
func (r *rig) enqueue(n int, key string, q jobs.Queue) int64 {
	r.t.Helper()
	id, err := pgstore.Enqueue(context.Background(), r.pool, "event.test", q, envelope(n, key, "TestJob"), r.clk.Now(), r.clk.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *rig) outboxStatus(id int64) (status string, attempts int64, available int64) {
	r.t.Helper()
	err := pgtest.Connect(r.t, r.db).QueryRow(context.Background(), `SELECT status, attempts, available_at FROM outbox WHERE id = $1`, id).Scan(&status, &attempts, &available)
	if err != nil {
		r.t.Fatal(err)
	}
	return
}

func (r *rig) depth(q jobs.Queue) int64 {
	r.t.Helper()
	n, err := r.q.Depth(context.Background(), q)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) dispatcher() *jobs.Dispatcher {
	return jobs.NewDispatcher(r.out, r.q, r.cfg, r.deps())
}
