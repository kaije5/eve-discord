package app

import (
	"context"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	alertspg "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/pgstore"
	marketpg "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
)

// monitoringWiring is the work-verification sampler (ADR 0026): one scheduled job that gathers
// the evidence of every stage under a shared cutoff and stores the assessment. The stored state
// is read by the private monitoring endpoints and by /metrics; this file mounts no route.
type monitoringWiring struct {
	jobs []jobs.Registration
	// ensure schedules the sample; run it at every start, before the engine.
	ensure func(context.Context) error
	// render adds the monitoring families to /metrics.
	render func(context.Context, *observe.Prom)
	// store is the monitoring history; only tests read it.
	store *monitoring.Store
}

// wireMonitoring builds the sampler over the market stages and the platform. Market data and market
// alerts are always wired in this build, so every stage has a provider; a stage that ever lacks one
// reads as missing evidence, never healthy. The gateway is not a dependency of this backend (Discord
// interactions arrive over HTTP, ADR 0043), so it is listed only when a probe is injected.
func wireMonitoring(db *pg.Pool, rds *redisx.Client, cfg *config.Config, opts Options, mk *market, clk clock.Clock, log *slog.Logger) *monitoringWiring {
	collect := marketpg.NewMonitor(db, cfg.Market.OrdersRefresh)
	evaluation := alertspg.NewEvaluationMonitor(db, collect, collect, cfg.Market.FreshnessLimit, clk.Now())
	delivery := alertspg.NewDeliveryMonitor(db)
	platform := monitoring.NewPlatformMonitor(monitoring.PlatformConfig{
		Database: db.Ping, Redis: rds.Ping, Due: db, Gateway: opts.MonitoringGateway, ESILastSuccess: mk.esi.LastSuccess,
	})
	store := monitoring.NewStore(db)
	sampler := monitoring.NewSampler(monitoring.SamplerConfig{
		Stages: []k.StageProvider{collect, evaluation, delivery}, Platform: platform, Store: store,
		Limits: k.NewThresholds(cfg.Market.OrdersRefresh, cfg.Market.FreshnessLimit), Clock: clk, Log: log,
	})
	return &monitoringWiring{
		jobs:   []jobs.Registration{monitoring.Registration(sampler)},
		store:  store,
		ensure: func(ctx context.Context) error { return monitoring.EnsureSchedule(ctx, db, clk.Now()) },
		render: func(ctx context.Context, p *observe.Prom) {
			cur, err := store.Current(ctx)
			if err != nil {
				log.Warn("monitoring state could not be read for /metrics", "error_category", "storage")
				cur = nil
			}
			open, err := store.OpenIncidentCounts(ctx)
			if err != nil {
				log.Warn("open incidents could not be counted for /metrics", "error_category", "storage")
				open = nil
			}
			monitoring.RenderMetrics(p, cur, open, clk.Now())
		},
	}
}
