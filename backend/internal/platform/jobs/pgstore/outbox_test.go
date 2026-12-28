package pgstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

type env struct {
	pool *pg.Pool
	out  *pgstore.Outbox
	clk  *clock.Manual
	db   pgtest.Database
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
	return env{pool: pool, out: pgstore.NewOutbox(pool), clk: clock.NewManual(1_800_000_000_000), db: db}
}

func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func envelope(n int, key string) job.Envelope {
	return job.Envelope{JobID: uuid(n), JobType: "SendNotification", SchemaVersion: 1, CreatedAt: 1, ScheduledFor: 1,
		CorrelationID: uuid(1000 + n), IdempotencyKey: key, Payload: json.RawMessage(`{"n":` + fmt.Sprint(n) + `}`)}
}

func enqueue(t *testing.T, e env, n int, key string, q jobs.Queue) int64 {
	t.Helper()
	id, err := pgstore.Enqueue(context.Background(), e.pool, "event.test", q, envelope(n, key), e.clk.Now(), e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestEnqueueIsIdempotentPerQueueAndKeyAndReturnsTheSameRow(t *testing.T) {
	e := setup(t)
	a := enqueue(t, e, 1, "k1", jobs.Notifications)
	again, err := pgstore.Enqueue(context.Background(), e.pool, "event.test", jobs.Notifications, envelope(2, "k1"), e.clk.Now(), e.clk.Now())
	if err != nil || again != a {
		t.Fatalf("second enqueue of the same key: id %d (want %d) err %v", again, a, err)
	}
	other := enqueue(t, e, 3, "k1", jobs.Maintenance) // same key, another queue: a different job
	if other == a {
		t.Fatal("the key is not scoped to the queue")
	}
	if n, _ := e.out.PendingCount(context.Background()); n != 2 {
		t.Fatalf("pending %d", n)
	}
}

func TestClaimTakesDuePendingRowsOfTheAskedQueuesInOrderAndLeasesThem(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := enqueue(t, e, 1, "a", jobs.Notifications)
	enqueue(t, e, 2, "b", jobs.Maintenance)
	third := enqueue(t, e, 3, "c", jobs.Notifications)
	future, err := pgstore.Enqueue(ctx, e.pool, "event.test", jobs.Notifications, envelope(4, "later"), e.clk.Now(), e.clk.Now().Plus(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := e.out.Claim(ctx, e.clk.Now(), 10, []jobs.Queue{jobs.Notifications})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != first || rows[1].ID != third {
		t.Fatalf("claimed %+v, want rows %d and %d of the Notifications queue in id order", rows, first, third)
	}
	if rows[0].Queue != jobs.Notifications || rows[0].Envelope.JobID != uuid(1) || rows[0].LeaseUntil != e.clk.Now().Plus(pgstore.ClaimLease) {
		t.Fatalf("row %+v", rows[0])
	}
	if again, _ := e.out.Claim(ctx, e.clk.Now(), 10, []jobs.Queue{jobs.Notifications}); len(again) != 0 {
		t.Fatalf("a leased row was claimed again: %+v", again)
	}
	if none, _ := e.out.Claim(ctx, e.clk.Now(), 10, nil); len(none) != 0 {
		t.Fatal("no queues asked, rows returned")
	}
	// The future row becomes due with the clock.
	e.clk.Advance(2 * time.Hour)
	later, _ := e.out.Claim(ctx, e.clk.Now(), 10, []jobs.Queue{jobs.Notifications})
	var ids []int64
	for _, r := range later {
		ids = append(ids, r.ID)
	}
	if len(ids) != 3 { // the two whose lease ran out, and the now-due one
		t.Fatalf("after the lease and the delay: %v (future row %d)", ids, future)
	}
}

func TestTwoClaimersNeverTakeTheSameRow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for i := 1; i <= 40; i++ {
		enqueue(t, e, i, fmt.Sprintf("k%d", i), jobs.MarketOrders)
	}
	var wg sync.WaitGroup
	got := make([][]pgstore.Row, 4)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := e.out.Claim(ctx, e.clk.Now(), 40, []jobs.Queue{jobs.MarketOrders})
			if err != nil {
				t.Error(err)
			}
			got[i] = rows
		}()
	}
	wg.Wait()
	seen := map[int64]bool{}
	for _, rows := range got {
		for _, r := range rows {
			if seen[r.ID] {
				t.Fatalf("row %d was claimed twice", r.ID)
			}
			seen[r.ID] = true
		}
	}
	if len(seen) != 40 {
		t.Fatalf("%d of 40 rows claimed", len(seen))
	}
}

// A claimant whose lease ran out must not be able to mark the row: a second claimant owns it.
func TestOnlyTheCurrentLeaseHolderCanPublishOrFailARow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	enqueue(t, e, 1, "k", jobs.Notifications)
	stale, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications})
	e.clk.Advance(pgstore.ClaimLease + time.Second)
	current, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications})
	if len(stale) != 1 || len(current) != 1 || stale[0].LeaseUntil == current[0].LeaseUntil {
		t.Fatalf("stale %+v current %+v", stale, current)
	}
	if err := e.out.MarkPublishedClaimed(ctx, stale[0], e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.out.MarkAttemptFailedClaimed(ctx, stale[0].ID, stale[0].LeaseUntil, e.clk.Now(), "late", 3); err != nil {
		t.Fatal(err)
	}
	if status, attempts := rowState(t, e, stale[0].ID); status != "pending" || attempts != 0 {
		t.Fatalf("a stale claimant changed the row: %s attempts %d", status, attempts)
	}
	if err := e.out.MarkPublishedClaimed(ctx, current[0], e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if status, _ := rowState(t, e, current[0].ID); status != "published" {
		t.Fatalf("status %s", status)
	}
}

func rowState(t *testing.T, e env, id int64) (string, int64) {
	t.Helper()
	var status string
	var attempts int64
	if err := pgtest.Connect(t, e.db).QueryRow(context.Background(), `SELECT status, attempts FROM outbox WHERE id = $1`, id).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	return status, attempts
}

func TestFailuresRetryUntilTheLimitThenParkTheRowAndTruncateTheMessage(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := enqueue(t, e, 1, "k", jobs.Notifications)
	retryAt := e.clk.Now().Plus(30 * time.Second)
	long := strings.Repeat("x", 900)
	for i := 1; i <= 3; i++ {
		if err := e.out.MarkAttemptFailed(ctx, id, retryAt, long, 3); err != nil {
			t.Fatal(err)
		}
		status, attempts := rowState(t, e, id)
		want := "pending"
		if i == 3 {
			want = "failed"
		}
		if status != want || attempts != int64(i) {
			t.Fatalf("after failure %d: %s attempts %d", i, status, attempts)
		}
	}
	var msg string
	var avail int64
	_ = pgtest.Connect(t, e.db).QueryRow(ctx, `SELECT last_error, available_at FROM outbox WHERE id = $1`, id).Scan(&msg, &avail)
	if len(msg) != 500 || avail != int64(retryAt) {
		t.Fatalf("message length %d available_at %d", len(msg), avail)
	}
}

func TestAnUndecodableRowIsParkedNotReturnedAndNeverBlocksTheQueue(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	c := pgtest.Connect(t, e.db)
	if _, err := c.Exec(ctx, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
		VALUES ('bad', 'x', 'jobs:notifications', 'not json', 'bad-key', 'pending', $1, $1)`, int64(e.clk.Now())); err != nil {
		t.Fatal(err)
	}
	good := enqueue(t, e, 1, "ok", jobs.Notifications)
	rows, err := e.out.Claim(ctx, e.clk.Now(), 10, jobs.AllQueues)
	if err != nil || len(rows) != 1 || rows[0].ID != good {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	var failed int
	_ = c.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE status = 'failed' AND event_id = 'bad'`).Scan(&failed)
	if failed != 1 {
		t.Fatalf("the undecodable row was not parked as failed (%d)", failed)
	}
}

func TestReleaseMakesARowAvailableAgainOnlyForItsOwnLease(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	enqueue(t, e, 1, "k", jobs.Notifications)
	rows, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications})
	stale := rows[0]
	stale.LeaseUntil++ // someone else's lease
	if err := e.out.ReleaseClaimed(ctx, stale, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if again, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications}); len(again) != 0 {
		t.Fatal("a foreign release freed the row")
	}
	if err := e.out.ReleaseClaimed(ctx, rows[0], e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if again, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications}); len(again) != 1 {
		t.Fatal("the lease holder could not release its row")
	}
}

// After a crash between "published to Redis" and "finished", the row is published but nothing
// recorded a result. Recovery puts it back, unless a result exists; a recorded retry sets the
// time and the next attempt number.
func TestRecoveryRequeuesPublishedRowsWithoutAResultAndLeavesTheRestAlone(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	c := pgtest.Connect(t, e.db)
	ids := map[string]int64{}
	for i, name := range []string{"lost", "done", "dead", "retry", "abandoned", "pending"} {
		ids[name] = enqueue(t, e, i+1, name, jobs.Notifications)
	}
	for _, name := range []string{"lost", "done", "dead", "retry", "abandoned"} {
		if err := e.out.MarkPublished(ctx, ids[name], e.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(jobID string, attempt int, key, status, category string, retryAt *int64) {
		if _, err := c.Exec(ctx, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, error_category, retry_at)
			VALUES ($1, $2, 'SendNotification', $3, $4, $5, 1, NULLIF($6, ''), $7)`, jobID, attempt, key, uuid(9), status, category, retryAt); err != nil {
			t.Fatal(err)
		}
	}
	at := int64(e.clk.Now().Plus(time.Minute))
	exec(uuid(2), 0, "done", "succeeded", "", nil)
	exec(uuid(3), 0, "dead", "dead_lettered", "", nil)
	exec(uuid(4), 0, "retry", "retry", "", &at)
	exec(uuid(5), 0, "abandoned", "failed", "Abandoned", nil)

	n, err := e.out.RecoverUnfinished(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 { // lost, retry, abandoned
		t.Fatalf("recovered %d rows, want 3 (lost, retry, abandoned)", n)
	}
	for name, want := range map[string]string{"lost": "pending", "retry": "pending", "abandoned": "pending", "done": "published", "dead": "published", "pending": "pending"} {
		if got, _ := rowState(t, e, ids[name]); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	var avail int64
	var raw string
	if err := c.QueryRow(ctx, `SELECT available_at, envelope FROM outbox WHERE id = $1`, ids["retry"]).Scan(&avail, &raw); err != nil {
		t.Fatal(err)
	}
	var back job.Envelope
	_ = json.Unmarshal([]byte(raw), &back)
	if avail != at || back.Attempt != 1 {
		t.Fatalf("retry row: available_at %d (want %d) attempt %d (want 1)", avail, at, back.Attempt)
	}
	if again, _ := e.out.RecoverUnfinished(ctx, 100); again != 0 {
		t.Fatalf("a second recovery changed %d rows", again)
	}
}

func TestPublishedRowsOlderThanTheCutoffArePrunedInBatches(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		id := enqueue(t, e, i, fmt.Sprintf("k%d", i), jobs.Maintenance)
		if i <= 4 {
			_ = e.out.MarkPublished(ctx, id, e.clk.Now().Plus(time.Duration(i)*time.Minute))
		}
	}
	cutoff := e.clk.Now().Plus(3*time.Minute + time.Second)
	n, err := e.out.DeletePublishedBefore(ctx, cutoff, 2)
	if err != nil || n != 2 {
		t.Fatalf("first batch deleted %d err %v", n, err)
	}
	n, _ = e.out.DeletePublishedBefore(ctx, cutoff, 2)
	if n != 1 {
		t.Fatalf("second batch deleted %d", n)
	}
	if pending, _ := e.out.PendingCount(ctx); pending != 1 {
		t.Fatalf("pending %d: the unpublished row must stay", pending)
	}
}

// The business write and the event that announces it commit together or not at all.
var (
	createOrders = pg.Static("test.outbox.orders.create", `CREATE TABLE IF NOT EXISTS orders_test (id bigint PRIMARY KEY, note text NOT NULL)`)
	insertOrder  = pg.Static("test.outbox.orders.insert", `INSERT INTO orders_test (id, note) VALUES ($1, $2)`)
	countOrders  = pg.Static("test.outbox.orders.count", `SELECT count(*) FROM orders_test`)
)

func counts(t *testing.T, e env) (orders, outbox int64) {
	t.Helper()
	ctx := context.Background()
	if err := e.pool.QueryRow(ctx, countOrders).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if err := pgtest.Connect(t, e.db).QueryRow(ctx, `SELECT count(*) FROM outbox`).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	return
}

func TestADomainWriteAndItsEventCommitTogether(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, createOrders); err != nil {
		t.Fatal(err)
	}
	err := e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, insertOrder, int64(1), "first"); err != nil {
			return err
		}
		_, err := pgstore.Enqueue(ctx, tx, "orders.created", jobs.Notifications, envelope(1, "order-1"), e.clk.Now(), e.clk.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if o, x := counts(t, e); o != 1 || x != 1 {
		t.Fatalf("orders %d outbox %d", o, x)
	}
}

// The outbox insert fails after the business row was written (the event id is already taken by an
// unrelated row). Nothing may remain of either write.
func TestAFailureBetweenTheDomainWriteAndTheOutboxInsertRollsBackBoth(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, createOrders); err != nil {
		t.Fatal(err)
	}
	enqueue(t, e, 7, "taken", jobs.Maintenance) // its job id (event_id) is uuid(7)
	err := e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, insertOrder, int64(1), "doomed"); err != nil {
			return err
		}
		_, err := pgstore.Enqueue(ctx, tx, "orders.created", jobs.Notifications, envelope(7, "order-1"), e.clk.Now(), e.clk.Now())
		return err
	})
	if pg.Code(err) != "23505" {
		t.Fatalf("err = %v, want a unique violation from the outbox insert", err)
	}
	if o, x := counts(t, e); o != 0 || x != 1 {
		t.Fatalf("orders %d outbox %d: the domain row survived the failed event insert", o, x)
	}
}

func TestAnErrorAfterTheEnqueueRollsBackTheEventToo(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, createOrders); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("business rule failed after the event was queued")
	err := e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := pgstore.Enqueue(ctx, tx, "orders.created", jobs.Notifications, envelope(1, "order-1"), e.clk.Now(), e.clk.Now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, insertOrder, int64(1), "x"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if o, x := counts(t, e); o != 0 || x != 0 {
		t.Fatalf("orders %d outbox %d", o, x)
	}
}

// A retried transaction enqueues again, and the (queue, key) uniqueness makes that a no-op: the
// event exists once however many times the body ran.
func TestARetriedTransactionLeavesExactlyOneEvent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, createOrders); err != nil {
		t.Fatal(err)
	}
	runs := 0
	err := e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		runs++
		if _, err := tx.Exec(ctx, insertOrder, int64(1), "x"); err != nil {
			return err
		}
		if _, err := pgstore.Enqueue(ctx, tx, "orders.created", jobs.Notifications, envelope(1, "order-1"), e.clk.Now(), e.clk.Now()); err != nil {
			return err
		}
		if runs == 1 {
			return &pgconn.PgError{Code: "40001", Message: "simulated serialization failure"}
		}
		return nil
	})
	if err != nil || runs != 2 {
		t.Fatalf("runs %d err %v", runs, err)
	}
	if o, x := counts(t, e); o != 1 || x != 1 {
		t.Fatalf("orders %d outbox %d after a retry", o, x)
	}
}

func TestReleaseGivesARowBackAtOnceWithoutCountingAnAttempt(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := enqueue(t, e, 1, "k", jobs.Notifications)
	if rows, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications}); len(rows) != 1 {
		t.Fatal("not claimed")
	}
	if err := e.out.Release(ctx, id, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	rows, _ := e.out.Claim(ctx, e.clk.Now(), 1, []jobs.Queue{jobs.Notifications})
	if len(rows) != 1 || rows[0].Attempts != 0 {
		t.Fatalf("rows after release: %+v", rows)
	}
}

func TestAnEnvelopeWithoutAnObjectPayloadIsRefusedBeforeAnyWrite(t *testing.T) {
	e := setup(t)
	for _, payload := range []json.RawMessage{nil, json.RawMessage(`[]`), json.RawMessage(`"x"`)} {
		env := envelope(1, "k")
		env.Payload = payload
		if _, err := pgstore.Enqueue(context.Background(), e.pool, "event.test", jobs.Notifications, env, e.clk.Now(), e.clk.Now()); !errors.Is(err, pgstore.ErrBadEnvelope) {
			t.Fatalf("payload %q: err = %v", payload, err)
		}
	}
	if _, err := pgstore.Enqueue(context.Background(), e.pool, "event.test", jobs.Queue("Nowhere"), envelope(1, "k"), e.clk.Now(), e.clk.Now()); err == nil {
		t.Fatal("an unknown queue was accepted")
	}
	if n, _ := e.out.PendingCount(context.Background()); n != 0 {
		t.Fatalf("%d rows written", n)
	}
}
