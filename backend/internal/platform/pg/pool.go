// Package pg is the PostgreSQL facility of the platform: a bounded pool with server-side timeouts,
// checked statements, transactions that retry only when replay is safe, and the counters that
// make contention visible. Database types stay inside adapters; nothing here knows a feature.
package pg

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// ApplicationName identifies the application in pg_stat_activity.
const ApplicationName = "eve-companion"

// Config sizes the pool and sets the server-side limits every connection starts with.
type Config struct {
	URL              secret.Secret
	MaxConns         int32
	AcquireTimeout   time.Duration // how long a caller waits for a pooled connection
	StatementTimeout time.Duration
	LockTimeout      time.Duration
	IdleInTxTimeout  time.Duration
}

// ErrAcquireTimeout means every pooled connection stayed busy for the whole acquire timeout.
var ErrAcquireTimeout = errors.New("timed out waiting for a database connection")

type counters struct {
	retries, serializationFailures, deadlocks, lockTimeouts atomic.Uint64
}

// Pool is a bounded PostgreSQL connection pool.
type Pool struct {
	pool        *pgxpool.Pool
	acquireWait *observe.Histogram
	acquireTO   time.Duration
	counters    counters
}

// Open connects and verifies the connection. Errors name the cause and never the URL.
func Open(ctx context.Context, cfg Config) (*Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.URL.Reveal())
	if err != nil {
		return nil, errors.New("database URL is invalid")
	}
	if cfg.MaxConns < 1 {
		return nil, errors.New("database pool needs at least one connection")
	}
	pc.MaxConns = cfg.MaxConns
	rp := pc.ConnConfig.RuntimeParams
	rp["application_name"] = ApplicationName
	rp["statement_timeout"] = millis(cfg.StatementTimeout)
	rp["lock_timeout"] = millis(cfg.LockTimeout)
	rp["idle_in_transaction_session_timeout"] = millis(cfg.IdleInTxTimeout)
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, openError(err)
	}
	p := &Pool{pool: pool, acquireWait: observe.StandardHistogram(), acquireTO: cfg.AcquireTimeout}
	if err := p.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

func millis(d time.Duration) string {
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("%d", ms)
}

// ConnectError turns a connection failure into a message that names the cause and never the URL
// or any server-provided text. Other platform packages that open their own connection use it.
func ConnectError(err error) error { return openError(err) }

func openError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "28P01", "28000":
			return errors.New("database authentication failed")
		case "3D000":
			return errors.New("database not found")
		case "53300":
			return errors.New("database has too many connections")
		case "57P03":
			return errors.New("database is unavailable (starting up)")
		}
		return errors.New("database refused the connection")
	}
	return errors.New("database connection failed or timed out")
}

// Ping checks that a connection can be made and the server answers.
func (p *Pool) Ping(ctx context.Context) error {
	if err := p.pool.Ping(ctx); err != nil {
		return openError(err)
	}
	return nil
}

// Close waits for borrowed connections and closes the pool.
func (p *Pool) Close() { p.pool.Close() }

// acquire borrows a connection, bounded by the acquire timeout.
func (p *Pool) acquire(ctx context.Context) (*pgxpool.Conn, error) {
	started := time.Now()
	actx, cancel := context.WithTimeout(ctx, p.acquireTO)
	defer cancel()
	c, err := p.pool.Acquire(actx)
	p.acquireWait.Observe(time.Since(started))
	if err != nil {
		if ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) {
			return nil, ErrAcquireTimeout
		}
		return nil, err
	}
	return c, nil
}

// RenderMetrics writes the pool metrics: size by state, acquire wait and the rollback and retry
// counters. They carry no per-user labels.
func (p *Pool) RenderMetrics(_ context.Context, out *observe.Prom) {
	st := p.pool.Stat()
	idle := uint64(st.IdleConns())
	inUse := uint64(st.AcquiredConns())
	out.GaugeLabelled("db_pool_connections", "Pooled database connections by state.", []observe.Series{
		{Labels: []observe.Label{{Name: "state", Value: "idle"}}, Value: idle},
		{Labels: []observe.Label{{Name: "state", Value: "in_use"}}, Value: inUse},
	})
	out.Gauge("db_pool_max_connections", "Configured size limit of the database pool.", uint64(st.MaxConns()))
	out.Histogram("db_acquire_duration_seconds", "Time to check out a connection.", p.acquireWait)
	out.CounterLabelled("db_transaction_rollbacks_total", "Transactions rolled back by a concurrent change, by cause.", []observe.Series{
		{Labels: []observe.Label{{Name: "cause", Value: "serialization_failure"}}, Value: p.counters.serializationFailures.Load()},
		{Labels: []observe.Label{{Name: "cause", Value: "deadlock"}}, Value: p.counters.deadlocks.Load()},
		{Labels: []observe.Label{{Name: "cause", Value: "lock_timeout"}}, Value: p.counters.lockTimeouts.Load()},
	})
	out.Counter("db_transaction_retries_total", "Transactions run again after a retryable failure.", p.counters.retries.Load())
}
