package pg

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

// Isolation is the transaction isolation level.
type Isolation int

// The levels the application uses. ReadCommitted is the default.
const (
	ReadCommitted Isolation = iota
	RepeatableRead
	Serializable
)

// TxOptions configures one transaction.
type TxOptions struct {
	Isolation Isolation
	ReadOnly  bool
	// MaxAttempts bounds how often the body runs when the server aborts the transaction with a
	// retryable error. Zero means three.
	MaxAttempts int
}

// NotAppliedError means a guarded update changed a different number of rows than it must.
type NotAppliedError struct {
	Statement string
	Want, Got int64
}

func (e *NotAppliedError) Error() string {
	return fmt.Sprintf("%s changed %d rows, expected %d: the guard did not hold", e.Statement, e.Got, e.Want)
}

var advisoryLock = Static("pg.advisory_xact_lock", `SELECT pg_advisory_xact_lock($1)`)

// Tx is a running transaction. Use it only inside the body given to InTx. A Rows value must be
// closed before the next statement.
type Tx struct{ tx pgx.Tx }

// InTx runs fn in a transaction and commits when it returns nil; any error or panic rolls back.
//
// When the server aborts the transaction with a serialization failure (40001), a deadlock
// (40P01) or a lock timeout (55P03), the body runs again from the start, up to MaxAttempts times.
// That is safe because nothing the body did survived the rollback and the context it receives
// refuses network calls (see txguard), so no external effect can be repeated. The body must not
// keep state between attempts. Every other error is returned at once.
func (p *Pool) InTx(ctx context.Context, opts TxOptions, fn func(ctx context.Context, tx *Tx) error) error {
	max := opts.MaxAttempts
	if max < 1 {
		max = 3
	}
	for attempt := 1; ; attempt++ {
		err := p.runTx(ctx, opts, fn)
		if err == nil {
			return nil
		}
		switch Code(err) {
		case "40001":
			p.counters.serializationFailures.Add(1)
		case "40P01":
			p.counters.deadlocks.Add(1)
		case "55P03":
			p.counters.lockTimeouts.Add(1)
		default:
			return err
		}
		if attempt >= max || ctx.Err() != nil {
			return err
		}
		p.counters.retries.Add(1)
		if serr := p.sleep(ctx, backoff(attempt)); serr != nil {
			return err
		}
	}
}

func (p *Pool) runTx(ctx context.Context, opts TxOptions, fn func(ctx context.Context, tx *Tx) error) (err error) {
	conn, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	pgxOpts := pgx.TxOptions{IsoLevel: map[Isolation]pgx.TxIsoLevel{
		ReadCommitted: pgx.ReadCommitted, RepeatableRead: pgx.RepeatableRead, Serializable: pgx.Serializable,
	}[opts.Isolation]}
	if opts.ReadOnly {
		pgxOpts.AccessMode = pgx.ReadOnly
	}
	tx, err := conn.BeginTx(ctx, pgxOpts)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	rollback := func() {
		// The caller's context may be the reason we are here; the rollback must still happen.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rctx)
	}
	defer func() {
		if r := recover(); r != nil {
			rollback()
			panic(r)
		}
	}()
	if err := fn(txguard.Mark(ctx), &Tx{tx: tx}); err != nil {
		rollback()
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		rollback()
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// backoff is a short exponential delay with jitter: 10 ms doubling to 160 ms, plus up to half.
func backoff(attempt int) time.Duration {
	if attempt > 5 {
		attempt = 5
	}
	d := 10 * time.Millisecond << (attempt - 1)
	return d + time.Duration(rand.Int64N(int64(d/2)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Exec runs a statement in the transaction and returns the number of rows it affected.
func (t *Tx) Exec(ctx context.Context, st Stmt, args ...any) (int64, error) {
	tag, err := t.tx.Exec(ctx, st.d.sql, args...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", st.d.name, err)
	}
	st.d.runs.Add(1)
	return tag.RowsAffected(), nil
}

// ExecExpect runs a guarded update: it fails with a NotAppliedError, which rolls the transaction
// back, unless exactly want rows changed. A "UPDATE ... WHERE state = 'x'" that no longer matches
// is how a lost race shows up; the caller decides whether that is an error or a no-op.
func (t *Tx) ExecExpect(ctx context.Context, want int64, st Stmt, args ...any) error {
	n, err := t.Exec(ctx, st, args...)
	if err != nil {
		return err
	}
	if n != want {
		return &NotAppliedError{Statement: st.d.name, Want: want, Got: n}
	}
	return nil
}

// Query runs a statement that returns rows. Close the rows before the next statement.
func (t *Tx) Query(ctx context.Context, st Stmt, args ...any) (Rows, error) {
	rows, err := t.tx.Query(ctx, st.d.sql, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", st.d.name, err)
	}
	return &txRows{Rows: rows, name: st.d.name, ev: evidence{runs: &st.d.runs}}, nil
}

type txRows struct {
	pgx.Rows
	name string
	ev   evidence
}

func (r *txRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	if r.Rows.Err() == nil {
		r.ev.record()
	}
	return false
}

func (r *txRows) Scan(dest ...any) error {
	err := r.Rows.Scan(dest...)
	if err == nil {
		r.ev.record()
	}
	return err
}

func (r *txRows) Err() error {
	if err := r.Rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", r.name, err)
	}
	return nil
}

// QueryRow runs a statement and returns its first row; Scan reports ErrNoRows when there is none.
func (t *Tx) QueryRow(ctx context.Context, st Stmt, args ...any) Row {
	rows, err := t.Query(ctx, st, args...)
	if err != nil {
		return errRow{err}
	}
	return &oneRow{rows: rows}
}

// LockAll takes transaction-scoped advisory locks on keys in ascending order, once each. Two
// transactions that need the same set of locks therefore queue instead of deadlocking, whatever
// order their callers listed them in. Build keys with KeyOf.
func (t *Tx) LockAll(ctx context.Context, keys ...int64) error {
	sorted := append([]int64(nil), keys...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	for i, k := range sorted {
		if i > 0 && k == sorted[i-1] {
			continue
		}
		if _, err := t.Exec(ctx, advisoryLock, k); err != nil {
			return err
		}
	}
	return nil
}

// KeyOf derives a stable advisory-lock key from its parts (FNV-1a over the parts separated by a
// zero byte). Name the owner first, for example KeyOf("accounts", "character", "42"), so
// unrelated locks cannot collide by accident. Changing this function moves every lock.
func KeyOf(parts ...string) int64 {
	h := fnv.New64a()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return int64(h.Sum64())
}
