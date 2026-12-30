package pgstore_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/retention/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const cutoff = 1_000

type env struct {
	pool  *pg.Pool
	store *pgstore.Store
	conn  *pgx.Conn
}

func setup(t *testing.T) env {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return env{pool: pool, store: pgstore.New(pool), conn: pgtest.Connect(t, db)}
}

func (e env) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func (e env) count(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	if err := e.conn.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// job inserts a published outbox row for key and, when status is set, one execution row.
func (e env) job(t *testing.T, key string, publishedAt int64, status, category string) {
	t.Helper()
	e.exec(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at, published_at)
VALUES ($1, 'Evt', 'Maintenance', '{}', $1, 'published', 0, 1, $2)`, key, publishedAt)
	if status != "" {
		e.execution(t, key, status, category, 2)
	}
}

func (e env) execution(t *testing.T, key, status, category string, finishedAt int64) {
	t.Helper()
	var cat any
	if category != "" {
		cat = category
	}
	e.exec(t, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at, error_category)
VALUES ($1, 0, 'Echo', $2, 'c', $3, 1, $4, $5)`, "job-"+key, key, status, finishedAt, cat)
}

func TestPrunesFinalJobsOlderThanTheCutoffWithTheirExecutionRows(t *testing.T) {
	e := setup(t)
	e.job(t, "ok-old", cutoff-1, "succeeded", "")
	e.job(t, "dead-old", cutoff-1, "dead_lettered", "PermanentInfra")
	e.job(t, "failed-old", cutoff-1, "failed", "PermanentInfra")
	e.job(t, "ok-at-cutoff", cutoff, "succeeded", "")
	e.job(t, "ok-new", cutoff+1, "succeeded", "")
	n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 100)
	if err != nil || n != 3 {
		t.Fatalf("removed %d, err %v", n, err)
	}
	if got := e.count(t, "outbox"); got != 2 {
		t.Fatalf("a row at the cutoff or newer must stay: %d outbox rows left", got)
	}
	if got := e.count(t, "job_executions"); got != 2 {
		t.Fatalf("%d execution rows left", got)
	}
	if n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 100); err != nil || n != 0 {
		t.Fatalf("a second run changed %d rows, err %v", n, err)
	}
}

func TestNeverPrunesWorkThatIsNotFinal(t *testing.T) {
	e := setup(t)
	e.job(t, "unstarted", cutoff-1, "", "")
	e.job(t, "running", cutoff-1, "running", "")
	e.job(t, "retry", cutoff-1, "retry", "TransientInfra")
	e.job(t, "abandoned", cutoff-1, "failed", "Abandoned")
	// A row that was never published is not touched either.
	e.exec(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ('p', 'Evt', 'Maintenance', '{}', 'pending', 'pending', 0, 1)`)
	// Old unfinished orphans: a retry and a running attempt with no outbox row.
	e.execution(t, "orphan-retry", "retry", "TransientInfra", 2)
	e.execution(t, "orphan-running", "running", "", 2)
	n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 100)
	if err != nil || n != 0 {
		t.Fatalf("removed %d unfinished rows, err %v", n, err)
	}
	if got := e.count(t, "outbox"); got != 5 {
		t.Fatalf("outbox rows %d", got)
	}
	if got := e.count(t, "job_executions"); got != 5 {
		t.Fatalf("execution rows %d", got)
	}
}

func TestBatchesAreBoundedAndProtectedRowsDoNotStarveEligibleOnes(t *testing.T) {
	e := setup(t)
	for i := range 3 {
		e.job(t, fmt.Sprintf("keep%d", i), cutoff-1, "retry", "")
	}
	for i := range 5 {
		e.job(t, fmt.Sprintf("old%d", i), cutoff-1, "succeeded", "")
	}
	var runs []int64
	for {
		n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 2)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		runs = append(runs, n)
	}
	if fmt.Sprint(runs) != "[2 2 1]" {
		t.Fatalf("batches %v", runs)
	}
	if got := e.count(t, "outbox"); got != 3 {
		t.Fatalf("outbox rows %d", got)
	}
}

func TestOldFinalExecutionRowsWithoutAnOutboxRowAreRemoved(t *testing.T) {
	e := setup(t)
	e.execution(t, "scheduled-ok", "succeeded", "", 2)
	e.execution(t, "scheduled-dup", "skipped_duplicate", "", 2)
	e.execution(t, "scheduled-retry", "retry", "", 2)
	e.execution(t, "scheduled-new", "succeeded", "", cutoff) // at the cutoff: kept
	n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 100)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, err %v", n, err)
	}
	if got := e.count(t, "job_executions"); got != 2 {
		t.Fatalf("execution rows %d", got)
	}
}

// The remaining budget of a batch goes to orphan execution rows after the outbox rows took theirs.
func TestOrphansUseOnlyTheBudgetTheOutboxRowsLeft(t *testing.T) {
	e := setup(t)
	e.job(t, "a", cutoff-1, "succeeded", "")
	e.execution(t, "o1", "succeeded", "", 2)
	e.execution(t, "o2", "succeeded", "", 2)
	n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 2)
	if err != nil || n != 2 {
		t.Fatalf("removed %d, err %v (one outbox row and one orphan fit in a batch of 2)", n, err)
	}
}

func TestACompletionGuardOutlivesEveryPrunedSuccessAndKeepsLateRedeliveryOut(t *testing.T) {
	e := setup(t)
	e.job(t, "unacked", 1, "succeeded", "")
	e.execution(t, "orphan", "succeeded", "", 2)
	if _, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 10); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "job_executions"); got != 0 {
		t.Fatalf("execution rows %d", got)
	}
	x := jobstore.NewExecutions(e.pool)
	for _, key := range []string{"unacked", "orphan"} {
		if ok, err := x.HasSucceeded(context.Background(), key); err != nil || !ok {
			t.Fatalf("%s: success forgotten after retention (%v, %v)", key, ok, err)
		}
	}
	if ok, _ := x.HasSucceeded(context.Background(), "other"); ok {
		t.Fatal("a key that never ran reads as succeeded")
	}
	// Pruning again, and pruning the guard's own key a second time, never removes a guard.
	e.execution(t, "orphan", "succeeded", "", 3)
	if _, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 10); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, "job_completion_guards"); got != 2 {
		t.Fatalf("guards %d, want 2: one per key, kept indefinitely", got)
	}
}

func TestAFailingStatementLeavesNothingHalfDeleted(t *testing.T) {
	e := setup(t)
	e.job(t, "old", cutoff-1, "succeeded", "")
	// Make the orphan statement fail after the outbox statements ran: its table is gone for it.
	e.exec(t, `CREATE OR REPLACE FUNCTION fail_outbox_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'boom'; END $$`)
	e.exec(t, `CREATE TRIGGER fail_outbox_delete BEFORE DELETE ON outbox FOR EACH ROW EXECUTE FUNCTION fail_outbox_delete()`)
	if _, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 10); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if e.count(t, "outbox") != 1 || e.count(t, "job_executions") != 1 {
		t.Fatal("the execution rows went although the outbox delete failed")
	}
	if e.count(t, "job_completion_guards") != 0 {
		t.Fatal("a guard was written by a rolled-back delete")
	}
}

func TestConcurrentPrunersRemoveEachRowOnceAndNeverFail(t *testing.T) {
	e := setup(t)
	for n := range 60 {
		e.job(t, fmt.Sprintf("k%d", n), 1, "succeeded", "")
	}
	var total atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, err := e.store.PruneJobs(context.Background(), clock.Millis(cutoff), 7)
				if err != nil {
					errs <- err
					return
				}
				if n == 0 {
					return
				}
				total.Add(n)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a pruner failed: %v", err)
	}
	if total.Load() != 60 {
		t.Fatalf("removed %d, want 60", total.Load())
	}
	if e.count(t, "outbox") != 0 || e.count(t, "job_executions") != 0 {
		t.Fatal("rows left")
	}
	if got := e.count(t, "job_completion_guards"); got != 60 {
		t.Fatalf("guards %d, want 60: exactly one per key", got)
	}
}

func TestRetryLookupUsesAGeneralKeyIndex(t *testing.T) {
	e := setup(t)
	rows, err := e.conn.Query(context.Background(), `SELECT indexname FROM pg_indexes WHERE tablename = 'job_executions' AND indexname = 'ix_job_executions_key_status_attempt'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("ix_job_executions_key_status_attempt is missing: retention and recovery lookups would scan")
	}
}

const week = 7 * 86_400_000

func (e env) bucket(t *testing.T, start int64) {
	t.Helper()
	e.exec(t, `INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms)
VALUES ($1, 1, 0, $1, $1, 0)`, start)
	e.exec(t, `INSERT INTO monitoring_bucket_series (bucket_start, series, last_status, worst_status, outcomes) VALUES ($1, 'overall', 'ok', 'ok', '')`, start)
}

func (e env) incident(t *testing.T, reason string, resolvedAt *int64) {
	t.Helper()
	e.exec(t, `INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at, resolved_at)
VALUES ('collection', $1, 'degraded', 1, 1, 1, $2)`, reason, resolvedAt)
}

func TestMonitoringPruneRemovesWeekOldBucketsAndResolvedIncidentsButKeepsOpenOnes(t *testing.T) {
	e := setup(t)
	const bucketMs = 900_000
	now := int64(30 * 86_400_000)
	old := now - week - bucketMs
	atCutoff := now - week
	// atCutoff is a multiple of 900000? 30d and 7d are; the check constraint needs it.
	e.bucket(t, old)
	e.bucket(t, atCutoff)
	e.bucket(t, now-bucketMs)
	resolvedOld, resolvedAt, resolvedNew := atCutoff-1, atCutoff, now-1
	e.incident(t, "old-resolved", &resolvedOld)
	e.incident(t, "cutoff-resolved", &resolvedAt)
	e.incident(t, "new-resolved", &resolvedNew)
	e.incident(t, "old-open", nil)
	b, i, err := e.store.PruneMonitoring(context.Background(), clock.Millis(now), 100)
	if err != nil || b != 1 || i != 1 {
		t.Fatalf("removed %d buckets and %d incidents, err %v", b, i, err)
	}
	if got := e.count(t, "monitoring_buckets"); got != 2 {
		t.Fatalf("buckets %d: a bucket at the cutoff stays", got)
	}
	if got := e.count(t, "monitoring_bucket_series"); got != 2 {
		t.Fatalf("series rows %d: they go with their bucket", got)
	}
	if got := e.count(t, "monitoring_incidents"); got != 3 {
		t.Fatalf("incidents %d: open and cutoff incidents stay", got)
	}
}

func TestMonitoringPruneRespectsTheBatchAndAnEmptyTableIsANoOp(t *testing.T) {
	e := setup(t)
	if b, i, err := e.store.PruneMonitoring(context.Background(), clock.Millis(week*3), 5); err != nil || b != 0 || i != 0 {
		t.Fatalf("empty tables: %d, %d, %v", b, i, err)
	}
	for k := range 3 {
		e.bucket(t, int64(k)*900_000)
	}
	now := clock.Millis(week + 2*900_000)
	var got []int64
	for range 4 {
		b, _, err := e.store.PruneMonitoring(context.Background(), now, 1)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, b)
	}
	if fmt.Sprint(got) != "[1 1 0 0]" {
		t.Fatalf("buckets per call %v: the bucket at the cutoff must stay", got)
	}
}
