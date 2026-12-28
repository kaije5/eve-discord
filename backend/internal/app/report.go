package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/redisq"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
)

// WorkReport is the `companion work-report` command: the counts of the job system, read from
// PostgreSQL and, when it is reachable, from Redis. It changes nothing and applies no migration,
// so it is safe against a running deployment and against a freshly restored database. A database
// that has no job tables yet is an error, not an empty report.
func WorkReport(ctx context.Context, cfg *config.Config, log *slog.Logger) (jobs.WorkEvidence, error) {
	db, err := pg.Open(ctx, pg.Config{
		URL: cfg.Database.URL, MaxConns: 2, AcquireTimeout: cfg.Database.AcquireTimeout,
		StatementTimeout: cfg.Database.StatementTimeout, LockTimeout: cfg.Database.LockTimeout, IdleInTxTimeout: cfg.Database.IdleInTxTimeout,
	})
	if err != nil {
		return jobs.WorkEvidence{}, fmt.Errorf("postgres: %w", err)
	}
	defer db.Close()
	var probe jobs.QueueProbe
	// A short budget: the report is most wanted when Redis is the problem, so it must not hang on it.
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if rds, err := redisx.Open(rctx, redisx.Config{URL: cfg.Redis.URL, MaxRetries: -1}); err != nil {
		log.Warn("redis is not reachable; the report has no queue counts")
	} else {
		defer func() { _ = rds.Close() }()
		if keys, err := jobs.NewKeys(cfg.Redis.KeyNamespace); err == nil {
			probe = readOnly{redisq.NewQueues(rds.Redis(), keys), rctx}
		}
	}
	return jobs.Collect(ctx, pgstore.NewEvidence(db), probe, clock.System{}.Now())
}

// readOnly gives the probe the short deadline of the report's Redis budget.
type readOnly struct {
	q   *redisq.Queues
	ctx context.Context
}

func (r readOnly) Depth(_ context.Context, q jobs.Queue) (int64, error) { return r.q.Depth(r.ctx, q) }
func (r readOnly) DeadLetters(context.Context) (int64, error)           { return r.q.DeadLetters(r.ctx) }
func (r readOnly) Delayed(context.Context) (int64, error)               { return r.q.Delayed(r.ctx) }
