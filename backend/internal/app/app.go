// Package app is the composition root: it builds the platform from the validated configuration,
// wires the modules the build provides, and supervises start-up and shutdown. It contains no
// business decision. Mandatory wiring that is missing stops start-up; nothing is replaced by a
// silent empty implementation.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	colapp "github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	conapp "github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/webassets"
)

// provided lists the feature switches this build can honour. The modules of G03 to G05 add
// themselves here when they are wired; until then a switch that is on stops start-up.
var provided = map[string]bool{"web": true, "grants": true, "finance": true, "colonies": true, "inventory": true, "contracts": true, "industry": true, "logistics": true, "planning": true}

// Unsupported returns the enabled features this build does not provide, sorted.
func Unsupported(cfg *config.Config) []string {
	var out []string
	for _, f := range cfg.EnabledFeatures() {
		if !provided[f] {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// Running is a started process: listening, with its services supervised in the background.
type Running struct {
	addr net.Addr
	done chan struct{}
	err  error
	// link is the wired market alerts and stock the wired reservation service; only tests reach them
	// (export_test.go). Later waves hand stock to the modules that reserve.
	link  *marketLink
	stock *Stock
	// colonies is the wired colonies service, nil with the module off; only tests reach it.
	colonies *colapp.Service
	// contracts is the wired obligations console, nil with the module off; only tests reach it.
	contracts *conapp.Service
	// industry and fill are the wired industry services, nil with the module off; only tests reach
	// them.
	industry *indapp.Service
	fill     *indapp.FillService
	// logistics is the wired trip service, nil with the module off; only tests reach it.
	logistics *logapp.Service
	// planning is the wired goal service, nil with the module off; only tests reach it.
	planning *planapp.Service
	// trees is the wired build tree use cases, nil with planning off; only tests reach it until the
	// routes (T8) do.
	trees *planapp.Trees
	// profit is the wired profit finder, nil with planning off; only tests reach it until the routes
	// (T8) do.
	profit *planapp.Profit
	// today is the wired Today console; only tests reach it.
	today *todayapp.Service
	// hubs is the hub price and demand adapter planning's build trees use.
	hubs *HubMarkets
}

// Addr is the address the HTTP server listens on.
func (r *Running) Addr() net.Addr { return r.addr }

// Wait returns when every service has stopped, with the first failure. It can be called more
// than once. Cancel the context given to Start to stop the services.
func (r *Running) Wait() error { <-r.done; return r.err }

// prepareSchema applies the shared migration history when this process is the designated migrator
// (the default), or checks that the database is complete when another process owns the schema.
// Either way the files must be the ones this build ships.
func prepareSchema(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	ms, err := migrate.LoadVerified(cfg.Database.MigrationsDir)
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	if cfg.Database.MigrateOnStart {
		if _, err := migrate.Apply(ctx, cfg.Database.URL, ms, log); err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		return nil
	}
	if err := migrate.Verify(ctx, cfg.Database.URL, ms); err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	return nil
}

// requireCutover is the start gate of a database that came from the Rust backend. With
// DATABASE__REQUIRE_CUTOVER on, nothing starts (and nothing is migrated) until the cutover tool
// has written its completion marker for this process's Redis namespace. Read-only.
func requireCutover(ctx context.Context, cfg *config.Config) error {
	if !cfg.Database.RequireCutover {
		return nil
	}
	switch err := cutover.RequireComplete(ctx, cfg.Database.URL, cfg.Redis.KeyNamespace); {
	case err == nil:
		return nil
	case errors.Is(err, cutover.ErrNamespaceMismatch):
		return fmt.Errorf("cutover: the completion marker names a different Redis namespace than EVE_COMPANION__REDIS__KEY_NAMESPACE: %w", err)
	case errors.Is(err, cutover.ErrNotComplete):
		return fmt.Errorf("cutover: this database has no completion marker; run the cutover tool first (docs/operations/backup-restore.md): %w", err)
	default:
		return fmt.Errorf("cutover: %w", err)
	}
}

// Migrate is the `companion migrate` command: apply the shared history once and report.
func Migrate(ctx context.Context, cfg *config.Config, log *slog.Logger) (migrate.Report, error) {
	ms, err := migrate.LoadVerified(cfg.Database.MigrationsDir)
	if err != nil {
		return migrate.Report{}, fmt.Errorf("migrations: %w", err)
	}
	rep, err := migrate.Apply(ctx, cfg.Database.URL, ms, log)
	if err != nil {
		return rep, fmt.Errorf("migrations: %w", err)
	}
	return rep, nil
}

// Start connects the dependencies and begins serving. It fails fast, naming the dependency
// (never its address or credentials), and everything stops when ctx is cancelled.
func Start(ctx context.Context, cfg *config.Config, log *slog.Logger) (*Running, error) {
	return StartWith(ctx, cfg, log, Options{})
}

// StartWith is Start with the job types and test replacements of opts.
func StartWith(ctx context.Context, cfg *config.Config, log *slog.Logger, opts Options) (*Running, error) {
	if missing := Unsupported(cfg); len(missing) > 0 {
		return nil, fmt.Errorf("feature(s) %s are switched on but not provided by this build; switch them off or run the Rust build", strings.Join(missing, ", "))
	}
	var site *webassets.Site
	if cfg.Web.Enabled {
		var err error
		if site, err = webassets.Load(cfg.Web.AssetsDir); err != nil {
			return nil, fmt.Errorf("web: %w", err)
		}
	}
	if err := requireCutover(ctx, cfg); err != nil {
		return nil, err
	}
	if err := prepareSchema(ctx, cfg, log); err != nil {
		return nil, err
	}
	db, err := pg.Open(ctx, pg.Config{
		URL: cfg.Database.URL, MaxConns: int32(cfg.Database.MaxConnections), AcquireTimeout: cfg.Database.AcquireTimeout,
		StatementTimeout: cfg.Database.StatementTimeout, LockTimeout: cfg.Database.LockTimeout, IdleInTxTimeout: cfg.Database.IdleInTxTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	rds, err := redisx.Open(ctx, redisx.Config{URL: cfg.Redis.URL, MaxRetries: int(cfg.Redis.RetryMaxAttempts)})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	closeAll := func() { db.Close(); _ = rds.Close() }
	clk := opts.Clock
	if clk == nil {
		clk = clock.System{}
	}
	opts.shared = &esiHolder{}
	fin, err := newFinanceParts(db, cfg, opts, clk)
	if err != nil {
		closeAll()
		return nil, err
	}
	colParts := newColoniesParts(db, clk)
	conParts := newContractsParts(db, clk)
	indParts := newIndustryParts(db, clk)
	logParts := newLogisticsParts(db)
	planParts := newPlanningParts(db)
	todayParts := newTodayParts(db)
	invParts := newInventoryParts(db)
	ident, err := wireIdentity(db, rds, cfg, opts, fin, colParts, conParts, indParts, logParts, planParts, todayParts, invParts)
	if err != nil {
		closeAll()
		return nil, err
	}
	mk, err := wireMarket(db, cfg, opts, ident, clk, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	col, err := wireColonies(colParts, db, cfg, opts, ident, clk, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	inv, err := wireInventory(invParts, db, cfg, ident, mk, clk)
	if err != nil {
		closeAll()
		return nil, err
	}
	con, err := wireContracts(conParts, db, cfg, opts, ident, mk, inv, clk, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	ind, err := wireIndustry(indParts, db, cfg, opts, ident, inv, clk, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	trips, err := wireLogistics(logParts, cfg, ident, mk, inv, clk, log)
	if err != nil {
		closeAll()
		return nil, err
	}
	plan, err := wirePlanning(planParts, cfg, ident, inv, col, ind, trips, mk, indParts, fin, clk)
	if err != nil {
		closeAll()
		return nil, err
	}
	td, err := wireToday(todayParts, ident, col, con, trips, ind, plan, clk)
	if err != nil {
		closeAll()
		return nil, err
	}
	sampler := wireMonitoring(db, rds, cfg, opts, mk, clk, log)
	opts.Jobs = append(append([]jobs.Registration(nil), opts.Jobs...), ident.jobs...)
	opts.Jobs = append(opts.Jobs, mk.jobs...)
	opts.Jobs = append(opts.Jobs, sampler.jobs...)
	opts.Jobs = append(opts.Jobs, col.jobs...)
	opts.Jobs = append(opts.Jobs, con.jobs...)
	opts.Jobs = append(opts.Jobs, ind.jobs...)
	ret := wireRetention(db, cfg, clk, log)
	opts.Jobs = append(opts.Jobs, ret.jobs...)
	eng, err := newEngine(db, rds, cfg, log, opts)
	if err != nil {
		closeAll()
		return nil, err
	}

	ops := httpserver.Ops{
		Timeout: 2 * time.Second,
		Probes: []httpserver.Probe{
			{Name: "postgres", Check: db.Ping},
			{Name: "redis", Check: rds.Ping},
		},
		Metrics: func(ctx context.Context) string {
			var p observe.Prom
			db.RenderMetrics(ctx, &p)
			eng.render(ctx, &p)
			sampler.render(ctx, &p)
			return p.String()
		},
	}
	mounts := append([]httpserver.Mount(nil), ident.mounts...)
	mounts = append(mounts, fin.mounts(ident.auth)...)
	mounts = append(mounts, col.mounts...)
	mounts = append(mounts, con.mounts...)
	mounts = append(mounts, inv.mounts...)
	mounts = append(mounts, ind.mounts...)
	mounts = append(mounts, trips.mounts...)
	mounts = append(mounts, plan.mounts...)
	mounts = append(mounts, td.mounts...)
	if site != nil {
		mounts = append(mounts,
			httpserver.Mount{Pattern: "GET /app", Aliases: []string{"GET /app/{path...}"}, Handler: site.Handler()},
			httpserver.APIFallback())
	}
	handler, err := httpserver.Build(ops, mounts...)
	if err != nil {
		closeAll()
		return nil, err
	}
	ln, err := httpserver.Listen(cfg.App.BindAddr.String())
	if err != nil {
		closeAll()
		return nil, err
	}
	if ident.register != nil {
		if err := ident.register(ctx); err != nil {
			_ = ln.Close()
			closeAll()
			return nil, fmt.Errorf("discord command registration failed: %w", err)
		}
	}
	// Demand and schedules are repaired before the loops start, so a crash between an alert's commit
	// and its hold, or a changed refresh interval, is settled before anything runs.
	if err := mk.reconcile(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if plan.restore != nil {
		if err := plan.restore(ctx); err != nil {
			_ = ln.Close()
			closeAll()
			return nil, err
		}
	}
	if err := sampler.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, fmt.Errorf("monitoring: %w", err)
	}
	if err := col.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if err := con.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if err := ind.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if err := trips.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if err := ret.ensure(ctx); err != nil {
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	if ident.ensure != nil {
		if err := ident.ensure(ctx); err != nil {
			_ = ln.Close()
			closeAll()
			return nil, err
		}
	}
	if ident.recover != nil {
		ident.recover(ctx, log)
	}
	engCtx, stopEngine := context.WithCancel(ctx)
	if err := eng.start(engCtx, cfg.App.ShutdownTimeout); err != nil {
		stopEngine()
		_ = ln.Close()
		closeAll()
		return nil, err
	}
	log.Info("listening", "addr", ln.Addr().String(), "environment", string(cfg.App.Environment))
	r := &Running{addr: ln.Addr(), done: make(chan struct{}), link: ident.link, stock: inv.stock, colonies: col.service, contracts: con.service, industry: ind.service, fill: ind.fill, logistics: trips.service, planning: plan.service, trees: plan.trees, profit: plan.profit, today: td.service, hubs: mk.hubs}
	go func() {
		err := httpserver.Serve(ctx, ln, handler, cfg.App.ShutdownTimeout)
		// The loops stop before the connections they use are closed.
		stopEngine()
		eng.wait()
		closeAll()
		log.Info("stopped")
		r.err = err
		close(r.done)
	}()
	return r, nil
}
