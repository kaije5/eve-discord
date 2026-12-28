package pg

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

var (
	xCreate = Static("test.tx.create", `CREATE TABLE IF NOT EXISTS ledger (id bigint PRIMARY KEY, v bigint NOT NULL)`)
	xAdd    = Static("test.tx.add", `INSERT INTO ledger (id, v) VALUES ($1, $2)`)
	xSum    = Static("test.tx.sum", `SELECT coalesce(sum(v), 0)::bigint FROM ledger`)
	xCount  = Static("test.tx.count", `SELECT count(*) FROM ledger`)
	xLock   = Static("test.tx.lock", `SELECT v FROM ledger WHERE id = $1 FOR UPDATE`)
	xBump   = Static("test.tx.bump", `UPDATE ledger SET v = v + 1 WHERE id = $1 AND v = $2`)
	xAll    = Static("test.tx.all", `SELECT v FROM ledger ORDER BY id`)
)

// txPool opens a pool on a private database whose deadlock detector fires quickly, and whose
// retry sleeps are no-ops so no test waits for a back-off.
func txPool(t *testing.T, mod func(*Config)) (*Pool, pgtest.Database) {
	t.Helper()
	db := pgtest.NewEmpty(t)
	if _, err := pgtest.Connect(t, db).Exec(context.Background(), `ALTER DATABASE `+db.Name+` SET deadlock_timeout = '100ms'`); err != nil {
		t.Fatal(err)
	}
	cfg := Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second}
	if mod != nil {
		mod(&cfg)
	}
	p, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	p.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	if _, err := p.Exec(context.Background(), xCreate); err != nil {
		t.Fatal(err)
	}
	return p, db
}

func rowsOf(t *testing.T, p *Pool) []int64 {
	t.Helper()
	rows, err := p.Query(context.Background(), xAll)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestInTxCommitsAndHandsTheBodyAMarkedContext(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	err := p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
		if !txguard.In(ctx) {
			t.Error("the body's context is not marked as inside a transaction")
		}
		_, err := tx.Exec(ctx, xAdd, int64(1), int64(10))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, p); len(got) != 1 || got[0] != 10 {
		t.Fatalf("rows %v", got)
	}
	if txguard.In(ctx) {
		t.Fatal("the caller's context was marked")
	}
}

func TestInTxRollsBackOnAnErrorAndOnAPanic(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	boom := errors.New("boom")
	if err := p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
		if _, err := tx.Exec(ctx, xAdd, int64(1), int64(1)); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a panic in the body was swallowed")
			}
		}()
		_ = p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
			_, _ = tx.Exec(ctx, xAdd, int64(2), int64(2))
			panic("body panicked")
		})
	}()
	if got := rowsOf(t, p); len(got) != 0 {
		t.Fatalf("rolled-back rows are visible: %v", got)
	}
	var n int64
	if err := p.QueryRow(ctx, xCount).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if st := p.pool.Stat(); st.AcquiredConns() != 0 {
		t.Fatalf("%d connections are still borrowed after rollback and panic", st.AcquiredConns())
	}
}

// Write skew: two serializable transactions each read the total and then add a row. The one that
// commits second cannot be right, the server refuses it, and the retry reads again.
func TestASerializationFailureIsRetriedAndTheSecondRunSeesTheFirstCommit(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	readA, doneB := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(doneB)
		<-readA
		if err := p.InTx(ctx, TxOptions{Isolation: Serializable}, func(ctx context.Context, tx *Tx) error {
			var sum int64
			if err := tx.QueryRow(ctx, xSum).Scan(&sum); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, xAdd, int64(2), sum+1)
			return err
		}); err != nil {
			t.Errorf("B: %v", err)
		}
	}()
	var attempts atomic.Int32
	err := p.InTx(ctx, TxOptions{Isolation: Serializable}, func(ctx context.Context, tx *Tx) error {
		first := attempts.Add(1) == 1
		var sum int64
		if err := tx.QueryRow(ctx, xSum).Scan(&sum); err != nil {
			return err
		}
		if first {
			close(readA)
			<-doneB
		}
		_, err := tx.Exec(ctx, xAdd, int64(1)+10*int64(attempts.Load()), sum+10)
		return err
	})
	wg.Wait()
	if err != nil {
		t.Fatalf("A: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("the body ran %d times, want 2", attempts.Load())
	}
	if got := rowsOf(t, p); len(got) != 2 {
		t.Fatalf("rows %v", got)
	}
	var sum int64
	_ = p.QueryRow(ctx, xSum).Scan(&sum)
	if sum != 1+11 { // B added 0+1; A's second run read 1 and added 1+10
		t.Fatalf("sum %d: the retry did not read the committed row", sum)
	}
	if p.counters.serializationFailures.Load() != 1 || p.counters.retries.Load() != 1 {
		t.Fatalf("counters: serialization %d retries %d", p.counters.serializationFailures.Load(), p.counters.retries.Load())
	}
}

func TestADeadlockVictimIsRetriedAndBothTransactionsFinish(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	for _, id := range []int64{1, 2} {
		if _, err := p.Exec(ctx, xAdd, id, int64(0)); err != nil {
			t.Fatal(err)
		}
	}
	aHolds, bHolds := make(chan struct{}), make(chan struct{})
	run := func(first, second int64, mine, theirs chan struct{}) error {
		var attempt atomic.Int32
		return p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
			n := attempt.Add(1)
			var v int64
			if err := tx.QueryRow(ctx, xLock, first).Scan(&v); err != nil {
				return err
			}
			if n == 1 {
				close(mine)
				<-theirs
			}
			return tx.QueryRow(ctx, xLock, second).Scan(&v)
		})
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = run(1, 2, aHolds, bHolds) }()
	go func() { defer wg.Done(); errs[1] = run(2, 1, bHolds, aHolds) }()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("errors: %v %v", errs[0], errs[1])
	}
	if p.counters.deadlocks.Load() < 1 || p.counters.retries.Load() < 1 {
		t.Fatalf("deadlocks %d retries %d: no victim was retried", p.counters.deadlocks.Load(), p.counters.retries.Load())
	}
}

func TestALockTimeoutIsRetriedOnceThenReportedWithItsCode(t *testing.T) {
	p, db := txPool(t, func(c *Config) { c.LockTimeout = 150 * time.Millisecond })
	ctx := context.Background()
	if _, err := p.Exec(ctx, xAdd, int64(1), int64(0)); err != nil {
		t.Fatal(err)
	}
	holder := pgtest.Connect(t, db)
	if _, err := holder.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT v FROM ledger WHERE id = 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	err := p.InTx(ctx, TxOptions{MaxAttempts: 2}, func(ctx context.Context, tx *Tx) error {
		runs.Add(1)
		var v int64
		return tx.QueryRow(ctx, xLock, int64(1)).Scan(&v)
	})
	if Code(err) != "55P03" {
		t.Fatalf("err = %v (code %q)", err, Code(err))
	}
	if runs.Load() != 2 || p.counters.lockTimeouts.Load() != 2 || p.counters.retries.Load() != 1 {
		t.Fatalf("runs %d lockTimeouts %d retries %d", runs.Load(), p.counters.lockTimeouts.Load(), p.counters.retries.Load())
	}
}

func TestOtherErrorsAreNeverRetried(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, xAdd, int64(1), int64(0)); err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	err := p.InTx(ctx, TxOptions{MaxAttempts: 5}, func(ctx context.Context, tx *Tx) error {
		runs.Add(1)
		_, err := tx.Exec(ctx, xAdd, int64(1), int64(0))
		return err
	})
	if Code(err) != "23505" || runs.Load() != 1 || p.counters.retries.Load() != 0 {
		t.Fatalf("err %v runs %d retries %d", err, runs.Load(), p.counters.retries.Load())
	}
}

func TestACancelledContextStopsRetrying(t *testing.T) {
	p, db := txPool(t, func(c *Config) { c.LockTimeout = 100 * time.Millisecond })
	if _, err := p.Exec(context.Background(), xAdd, int64(1), int64(0)); err != nil {
		t.Fatal(err)
	}
	holder := pgtest.Connect(t, db)
	_, _ = holder.Exec(context.Background(), `BEGIN`)
	_, _ = holder.Exec(context.Background(), `SELECT v FROM ledger WHERE id = 1 FOR UPDATE`)
	ctx, cancel := context.WithCancel(context.Background())
	var runs atomic.Int32
	err := p.InTx(ctx, TxOptions{MaxAttempts: 50}, func(ctx context.Context, tx *Tx) error {
		if runs.Add(1) == 2 {
			cancel()
		}
		var v int64
		return tx.QueryRow(ctx, xLock, int64(1)).Scan(&v)
	})
	if err == nil || runs.Load() > 3 {
		t.Fatalf("err %v after %d runs: cancellation did not stop the retries", err, runs.Load())
	}
}

// Taking locks in the order the caller happened to list them is how deadlocks start. LockAll takes
// them in key order: asked for 30, 10, 20 while another session holds 10, it waits at 10 holding
// nothing, where an unordered loop would already hold 30 and could be part of a cycle.
func TestAdvisoryLocksAreTakenInKeyOrderOnceEachAndHoldNothingWhileWaiting(t *testing.T) {
	p, db := txPool(t, nil)
	ctx := context.Background()
	holder, observer := pgtest.Connect(t, db), pgtest.Connect(t, db)
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock(10)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
			return tx.LockAll(ctx, 30, 10, 20, 30)
		})
	}()
	waitForBlockedAdvisoryLock(t, observer)
	var held int
	if err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted AND pid <> $1 AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, holderPID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("the waiting transaction already holds %d advisory locks: they were not taken in key order", held)
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_unlock(10)`); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// waitForBlockedAdvisoryLock returns once some session of this test's database waits for an
// advisory lock, which is observable server state, not a guess about elapsed time. pg_locks spans
// the whole server, and other test packages run against it at the same time.
func waitForBlockedAdvisoryLock(t *testing.T, c *pgx.Conn) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := c.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
			t.Error(err)
			return
		}
		if n > 0 {
			return
		}
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
	t.Error("no session ever waited for the advisory lock")
}

func TestKeyOfIsStableAndSeparatesParts(t *testing.T) {
	if KeyOf("accounts", "character", "42") != KeyOf("accounts", "character", "42") {
		t.Fatal("not stable")
	}
	if KeyOf("a", "bc") == KeyOf("ab", "c") {
		t.Fatal("the parts run together")
	}
	if KeyOf("accounts", "character", "42") == KeyOf("accounts", "character", "43") {
		t.Fatal("different ids share a key")
	}
	const want = -4311272846637093112 // pins the algorithm: a change would silently move every lock
	if got := KeyOf("accounts", "character", "42"); got != want {
		t.Fatalf("KeyOf = %d", got)
	}
}

func TestExecExpectRollsBackWhenTheGuardedUpdateDoesNotApply(t *testing.T) {
	p, _ := txPool(t, nil)
	ctx := context.Background()
	if _, err := p.Exec(ctx, xAdd, int64(1), int64(5)); err != nil {
		t.Fatal(err)
	}
	err := p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
		if _, err := tx.Exec(ctx, xAdd, int64(2), int64(9)); err != nil {
			return err
		}
		return tx.ExecExpect(ctx, 1, xBump, int64(1), int64(4)) // the row holds 5, not 4: the guard fails
	})
	var na *NotAppliedError
	if !errors.As(err, &na) || na.Want != 1 || na.Got != 0 || na.Statement != "test.tx.bump" {
		t.Fatalf("err = %v", err)
	}
	if got := rowsOf(t, p); len(got) != 1 || got[0] != 5 {
		t.Fatalf("the earlier write survived the failed guard: %v", got)
	}
	if err := p.InTx(ctx, TxOptions{}, func(ctx context.Context, tx *Tx) error {
		return tx.ExecExpect(ctx, 1, xBump, int64(1), int64(5))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTheCountersAreExported(t *testing.T) {
	p, _ := txPool(t, nil)
	p.counters.deadlocks.Add(2)
	p.counters.retries.Add(3)
	var out observe.Prom
	p.RenderMetrics(context.Background(), &out)
	text := out.String()
	for _, want := range []string{`db_transaction_rollbacks_total{cause="deadlock"} 2`, `db_transaction_retries_total 3`} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}
