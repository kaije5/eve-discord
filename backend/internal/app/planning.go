package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	colapp "github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	planpg "github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/pgstore"
	planweb "github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/web"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Compile-time proof that planning fits the ports of the modules it plugs into, and that the
// modules it consumes fit the interfaces it declared.
var (
	_ accapp.WorkspaceEraser = (*planapp.Eraser)(nil)
	_ todayapp.Source        = (*planapp.Attention)(nil)
	_ planapp.Availability   = (*invapp.Service)(nil)
	_ planapp.Forecasts      = (*colapp.Service)(nil)
	_ planapp.Pickups        = (*colapp.Service)(nil)
	_ planapp.Plans          = (*indapp.Service)(nil)
	_ planapp.Trips          = tripDeliveries{}
	_ planapp.Trips          = noTrips{}
	_ planapp.Lister         = (*planapp.Service)(nil)
	_ planweb.Console        = (*planapp.Service)(nil)
	_ planweb.TreeConsole    = (*planapp.Trees)(nil)
	_ planweb.ProfitConsole  = (*planapp.Profit)(nil)
)

// planningParts is what planning gives accounts, which is built first: its eraser. It exists
// whatever the switches say, so deletion works with the module off.
type planningParts struct {
	store  *planpg.Store
	eraser *planapp.Eraser
}

func newPlanningParts(db *pg.Pool) *planningParts {
	store := planpg.New(db)
	return &planningParts{store: store, eraser: planapp.NewEraser(store)}
}

// tripDeliveries gives planning the delivered return lines of logistics in the shape planning
// declared, so planning never imports logistics.
type tripDeliveries struct{ trips *logapp.Service }

func (t tripDeliveries) Delivered(ctx context.Context, a actor.Actor, prefix string) ([]planapp.DeliveredLine, error) {
	lines, err := t.trips.Delivered(ctx, a, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]planapp.DeliveredLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, planapp.DeliveredLine{LineID: l.LineID, RequirementRef: l.RequirementRef, TypeID: l.TypeID, Planned: l.Planned, Delivered: l.Delivered})
	}
	return out, nil
}

// noTrips is the trips view with the logistics module switched off: no trip exists, so nothing was
// delivered by one.
type noTrips struct{}

func (noTrips) Delivered(context.Context, actor.Actor, string) ([]planapp.DeliveredLine, error) {
	return nil, nil
}

// planning is the wired module: what it mounts and what it offers to Today.
type planning struct {
	mounts []httpserver.Mount
	// today is planning's source for the Today page; nil with the module off.
	today *planapp.Attention
	// service is the goal use cases; nil with the module off. Only tests reach it.
	service *planapp.Service
	// trees is the build tree use cases; nil with the module off. The tree routes reach it.
	trees *planapp.Trees
	// profit is the profit finder's use cases; nil with the module off. The finder's routes reach it.
	profit *planapp.Profit
	// restore holds again the markets of every active tree and of every workspace's profit finder; run
	// it at every start.
	restore func(context.Context) error
}

// wirePlanning completes the module once colonies, inventory, industry and logistics exist. With
// the module off it mounts nothing.
func wirePlanning(parts *planningParts, cfg *config.Config, ident *identity, inv *inventoryModule, col *colonies, ind *industry, trips *logistics, mk *market, indParts *industryParts, fin *financeParts, clk clock.Clock) (*planning, error) {
	out := &planning{}
	// Account deletion must release a tree's market holds even with the module off.
	parts.eraser.ReleaseTreeHolds(parts.store, treeHubs{mk.hubs})
	parts.eraser.ReleaseProfitHolds(profitMarkets{mk.hubs})
	if !cfg.Planning.Enabled {
		return out, nil
	}
	if inv.stock == nil || col.service == nil || ind.service == nil {
		return nil, errors.New("planning: goals need inventory, colonies and industry")
	}
	var tv planapp.Trips = noTrips{}
	if trips.service != nil {
		tv = tripDeliveries{trips.service}
	}
	svc, err := planapp.New(planapp.Deps{
		Store: parts.store, Stock: inv.stock.Inventory, Forecasts: col.service, Pickups: col.service,
		Plans: ind.service, Trips: tv, Clock: clk, IDs: id.Random{},
		Settings: planapp.Settings{SuggestionsEnabled: cfg.Planning.SuggestionsEnabled},
	})
	if err != nil {
		return nil, err
	}
	out.service = svc
	deps := planapp.TreeDeps{Service: svc, Store: parts.store, Recipes: treeRecipes{indapp.NewRecipes(indParts.store)}, Materials: treeMaterials{},
		Installs: treeInstalls{indapp.NewInstalls(indParts.store, clk)}, Profiles: treeProfiles{indParts.store},
		Stock: treeStock{inv.stock.Inventory}, Hubs: treeHubs{mk.hubs}, Plans: ind.service, Volumes: mk.catalog, Catalog: treeCatalog{mk.catalog}, Clock: clk, IDs: id.Random{}}
	if trips.service != nil {
		deps.TripLines = NewTripLines(trips.service)
	}
	trees, err := planapp.NewTrees(deps)
	if err != nil {
		return nil, err
	}
	out.trees = trees
	pdeps := planapp.ProfitDeps{Store: parts.store, Recipes: profitRecipes{indapp.NewCandidates(indParts.store, clk), deps.Recipes},
		Materials: deps.Materials, Markets: profitMarkets{mk.hubs}, Selling: profitSelling{indapp.NewSelling(indParts.store, clk)},
		Installs: deps.Installs, Stock: deps.Stock, Volumes: deps.Volumes, Profiles: deps.Profiles, Catalog: deps.Catalog,
		Formula: cfg.Industry.FormulaCheckedVersion, Clock: clk}
	// Finance switched off: no realized sale is shown, and the rows say nothing about one.
	if cfg.Finance.Enabled {
		pdeps.Realized = financeRealized{fin.svc}
	}
	profit, err := planapp.NewProfit(pdeps)
	if err != nil {
		return nil, err
	}
	out.profit = profit
	out.restore = func(ctx context.Context) error {
		n, err := trees.RestoreHolds(ctx)
		if err != nil {
			// A tree whose markets cannot be held now is held again by its next change or the next
			// start; it must not stop the application from starting.
			slog.Warn("planning could not restore the market holds of every tree", "restored", n, "error", err)
		}
		// The same for the profit finder: the next change, or the next list read, holds again.
		np, err := profit.RestoreHolds(ctx)
		if err != nil {
			slog.Warn("planning could not restore the market holds of every profit finder", "restored", np, "error", err)
		}
		return nil
	}
	out.today = planapp.NewAttention(svc)
	if ident.auth != nil {
		out.mounts = append(out.mounts, planweb.New(ident.auth, svc, trees).WithProfit(profit).WithNames(planningNames{mk.catalog}).Mounts()...)
	}
	return out, nil
}
