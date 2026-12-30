package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/redisq"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
)

// Options carry what the modules of later gates provide and what tests replace. The zero value is
// the production build: the job types of the wired modules, the system clock.
type Options struct {
	// Jobs are the job types the process runs. Every module registers its own here.
	Jobs []jobs.Registration
	// Clock replaces the system clock (tests).
	Clock clock.Clock
	// SSOBaseURL and DiscordBaseURL point the EVE SSO and Discord clients at a controlled server
	// (tests); empty means the real services.
	SSOBaseURL, DiscordBaseURL string
	// ESIBaseURL points the shared ESI client at a controlled server (tests); empty means the
	// configured EVE__ESI_BASE_URL.
	ESIBaseURL string
	// SDEBaseURL points the industry recipe reader at a controlled server (tests); empty means
	// the real static data export host.
	SDEBaseURL string
	// MonitoringGateway makes the monitoring sample list the Discord gateway as an optional
	// dependency, answering its state (nil: unknown). Production leaves it nil: this backend has no
	// gateway, and a dependency that can never report would hide platform warnings. Only the parity
	// harness sets it, to compare the sample with the Rust reference, which always lists one.
	MonitoringGateway func() *bool

	// shared is set by StartWith: what the modules of one process share (the one ESI client).
	shared *esiHolder
}

// jobsConfig maps the WORKERS__* and REDIS__* settings onto the engine's own configuration.
func jobsConfig(cfg *config.Config) jobs.Config {
	jc := jobs.DefaultConfig()
	w := cfg.Workers
	jc.StreamMaxLen = int64(cfg.Redis.StreamMaxLen)
	jc.LeaseTTL = cfg.Redis.LeaseTTL
	jc.ReclaimIdle = w.ReclaimIdle
	jc.GlobalConcurrency = int(w.GlobalConcurrency)
	jc.DefaultTimeout = w.ExecutionTimeout
	jc.DefaultMaxAttempts = w.MaxAttempts
	jc.RetryBase, jc.RetryMax = w.RetryBase, w.RetryMax
	jc.OutboxBatch = int(w.OutboxBatchSize)
	jc.OutboxPollInterval = w.OutboxPollInterval
	jc.SchedulerInterval = w.SchedulerInterval
	jc.BackpressureLimit = int64(w.BackpressureLimit)
	return jc
}

// engine is the running job system: the outbox dispatcher, the scheduler and the worker
// supervisor, each one loop over shared stores. No goroutine exists per user, alert or job type;
// the supervisor bounds the handlers it runs.
type engine struct {
	log     *slog.Logger
	tr      *redisq.Queues
	outbox  *pgstore.Outbox
	disp    *jobs.Dispatcher
	sched   *jobs.Scheduler
	sup     *jobs.Supervisor
	metrics *jobs.Metrics
	wg      sync.WaitGroup
}

func newEngine(db *pg.Pool, rds *redisx.Client, cfg *config.Config, log *slog.Logger, opts Options) (*engine, error) {
	var reg jobs.Registry
	for _, r := range opts.Jobs {
		reg.Register(r)
	}
	ready, err := reg.Ready()
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	jc := jobsConfig(cfg)
	if err := jc.Validate(); err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	keys, err := jobs.NewKeys(cfg.Redis.KeyNamespace)
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	tr := redisq.NewQueues(rds.Redis(), keys)
	metrics := jobs.NewMetrics()
	deps := jobs.Deps{Clock: opts.Clock, Metrics: metrics, Log: log}
	outbox := pgstore.NewOutbox(db)
	return &engine{
		log: log, tr: tr, outbox: outbox, metrics: metrics,
		disp:  jobs.NewDispatcher(outbox, tr, jc, deps),
		sched: jobs.NewScheduler(pgstore.NewSchedules(db), tr, jc, deps),
		sup:   jobs.NewSupervisor(pgstore.NewExecutions(db), tr, redisq.NewLeases(rds.Redis(), keys), ready, jc, deps),
	}, nil
}

// start creates the consumer groups, then runs the three loops until ctx ends. grace is how long
// the supervisor lets running handlers finish once ctx has ended. Call wait before closing the
// databases the loops use.
func (e *engine) start(ctx context.Context, grace time.Duration) error {
	if err := e.tr.EnsureGroups(ctx); err != nil {
		return fmt.Errorf("redis stream groups: %w", err)
	}
	for name, run := range map[string]func(context.Context) error{
		"outbox dispatcher": e.disp.Run,
		"scheduler":         e.sched.Run,
		"worker supervisor": func(ctx context.Context) error { return e.sup.Run(ctx, grace) },
	} {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			if err := run(ctx); err != nil {
				e.log.Error("job loop stopped with an error", "loop", name, "error", err)
			}
		}()
	}
	return nil
}

// wait returns when every loop has stopped.
func (e *engine) wait() { e.wg.Wait() }

// render writes the engine's series and the pending outbox depth to /metrics.
func (e *engine) render(ctx context.Context, p *observe.Prom) {
	e.metrics.Render(ctx, p)
	n, err := e.outbox.PendingCount(ctx)
	if err != nil {
		e.log.Warn("could not count pending outbox rows for /metrics", "error", err)
		return
	}
	p.Gauge("outbox_pending", "Outbox rows waiting to be published.", uint64(max(n, 0)))
}
