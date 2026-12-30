package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	alertspg "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/pgstore"
	marketpg "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	marketapp "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/retention"
	retentionpg "github.com/kaije5/eve-discord/backend/internal/platform/retention/pgstore"
)

// retentionModule is the RunRetention job (the reference's retention schedule): registered and
// scheduled whatever the feature switches say, because old rows exist whether or not a module is
// on. Pruning is idempotent and removes only finished work, so it is safe to leave running.
type retentionModule struct {
	jobs []jobs.Registration
	// ensure repairs the schedule; run it at every start.
	ensure func(context.Context) error
}

// marketRetention and alertsRetention adapt a module's own prune call to the consumer-owned
// interface of the retention job; neither module imports the job and the job imports neither.
type marketRetention struct{ s *marketpg.Store }

func (m marketRetention) PruneMarket(ctx context.Context, now clock.Millis, p retention.MarketPolicy, batch int) (retention.MarketPruned, error) {
	r, err := m.s.Prune(ctx, now, marketapp.RetentionPolicy{SnapshotDays: p.SnapshotDays, HistoryDays: p.HistoryDays, BaselineFloorDays: p.BaselineFloorDays}, batch)
	return retention.MarketPruned{Snapshots: r.Snapshots, HistoryRows: r.HistoryRows}, err
}

type alertsRetention struct{ s *alertspg.Store }

func (a alertsRetention) PruneAlerts(ctx context.Context, cutoff clock.Millis, batch int) (retention.AlertsPruned, error) {
	r, err := a.s.Prune(ctx, cutoff, batch)
	return retention.AlertsPruned{Events: r.Events, Alerts: r.Alerts}, err
}

var (
	_ retention.Jobs       = (*retentionpg.Store)(nil)
	_ retention.Monitoring = (*retentionpg.Store)(nil)
	_ retention.Market     = marketRetention{}
	_ retention.Alerts     = alertsRetention{}
)

func wireRetention(db *pg.Pool, cfg *config.Config, clk clock.Clock, log *slog.Logger) *retentionModule {
	platform := retentionpg.New(db)
	runner := retention.Runner{
		Jobs: platform, Monitoring: platform,
		// The prune calls read neither the planner nor the id source, so the stores need neither.
		Market:   marketRetention{marketpg.New(db, marketapp.Planner{})},
		Alerts:   alertsRetention{alertspg.New(db, nil)},
		Clock:    clk,
		Settings: retention.SettingsFrom(cfg),
	}
	return &retentionModule{
		jobs: []jobs.Registration{retention.Registration(runner, log)},
		ensure: func(ctx context.Context) error {
			if err := retention.EnsureSchedule(ctx, db, clk.Now()); err != nil {
				return fmt.Errorf("retention: %w", err)
			}
			return nil
		},
	}
}
