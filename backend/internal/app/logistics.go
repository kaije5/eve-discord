package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	accdiscord "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/discord"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	logdiscord "github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/discord"
	logpg "github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/pgstore"
	logweb "github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/web"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Compile-time proof that logistics fits the ports of the modules it plugs into, and that the
// modules it consumes fit the interfaces it declared.
var (
	_ accapp.WorkspaceEraser = (*logapp.Eraser)(nil)
	_ accapp.RemovalListener = (*logapp.Eraser)(nil)
	_ todayapp.Source        = (*logapp.Attention)(nil)
	_ logapp.Reservations    = (*invapp.Service)(nil)
	_ logapp.Stock           = stockOverview{}
	_ logapp.Lister          = (*logapp.Service)(nil)
	_ logweb.Console         = (*logapp.Service)(nil)
	_ logdiscord.Console     = (*logapp.Service)(nil)
	_ logdiscord.Workspaces  = (*accapp.Service)(nil)
	_ accdiscord.Extension   = (*lateTrips)(nil)
)

// logisticsParts is what logistics gives accounts, which is built first: its eraser and character
// listener. They exist whatever the switches say, so deletion works with the module off.
type logisticsParts struct {
	store  *logpg.Store
	eraser *logapp.Eraser
}

func newLogisticsParts(db *pg.Pool) *logisticsParts {
	store := logpg.New(db)
	return &logisticsParts{store: store, eraser: logapp.NewEraser(store)}
}

// stockOverview gives trips the stock groups that have free units, read through the inventory
// console. It maps inventory's lines to the shape logistics declared, so logistics never imports
// inventory.
type stockOverview struct{ console *invapp.Console }

func (s stockOverview) Lines(ctx context.Context, a actor.Actor) ([]logapp.StockLine, error) {
	ov, err := s.console.Overview(ctx, a)
	if err != nil {
		return nil, err
	}
	out := make([]logapp.StockLine, 0, len(ov.Lines))
	for _, l := range ov.Lines {
		if l.Available == 0 {
			continue
		}
		out = append(out, logapp.StockLine{Group: l.Key, TypeName: l.TypeName, LocationLabel: l.LocationLabel, Available: l.Available})
	}
	return out, nil
}

// lateTrips is the /eve-trips command, bound once logistics is wired. Until then (and with the
// module off) it has no command and owns no button, so the router behaves as without it.
type lateTrips struct{ a *logdiscord.Actions }

func (l *lateTrips) Commands() []discord.Command {
	if l.a == nil {
		return nil
	}
	return l.a.Commands()
}

func (l *lateTrips) OwnsButton(customID string) bool { return l.a != nil && l.a.OwnsButton(customID) }

func (l *lateTrips) Command(ctx context.Context, in discord.Interaction) discord.Reply {
	if l.a == nil {
		return discord.Reply{Title: "Unknown command", Lines: []string{"This command is not available."}}
	}
	return l.a.Command(ctx, in)
}

func (l *lateTrips) Button(ctx context.Context, in discord.Interaction) discord.Reply {
	if l.a == nil {
		return discord.Reply{Title: "This button does not work", Lines: []string{"It is not valid any more. Run the command again."}}
	}
	return l.a.Button(ctx, in)
}

// logistics is the wired module: what it mounts, what it offers to Today and to planning.
type logistics struct {
	mounts []httpserver.Mount
	// today is logistics' source for the Today page; nil with the module off.
	today *logapp.Attention
	// service is the trip use cases, which also carry the read-only delivery reference planning
	// consumes; nil with the module off.
	service *logapp.Service
	// ensure retries releases a crash left pending; run it at every start.
	ensure func(context.Context) error
}

// wireLogistics completes the module once accounts, market data and inventory exist. With the
// module off it mounts nothing and binds no command.
func wireLogistics(parts *logisticsParts, cfg *config.Config, ident *identity, mk *market, inv *inventoryModule, clk clock.Clock, log *slog.Logger) (*logistics, error) {
	out := &logistics{ensure: func(context.Context) error { return nil }}
	if !cfg.Logistics.Enabled {
		return out, nil
	}
	if inv.stock == nil || inv.console == nil {
		return nil, errors.New("logistics: trips need inventory")
	}
	svc, err := logapp.New(logapp.Deps{
		Store: parts.store, Stock: inv.stock.Inventory, Volumes: mk.catalog, Catalog: mk.catalog,
		StockLines: stockOverview{inv.console}, Clock: clk, IDs: id.Random{},
		ActorFor: authority.Mint,
		Settings: logapp.Settings{ExitStaleAfter: cfg.Logistics.ExitStaleAfter, DispatchEnabled: cfg.Logistics.DispatchEnabled},
	})
	if err != nil {
		return nil, err
	}
	out.service = svc
	out.today = logapp.NewAttention(svc)
	if ident.auth != nil {
		out.mounts = append(out.mounts, logweb.New(ident.auth, svc).Mounts()...)
	}
	ident.trips.a = logdiscord.New(svc, ident.acc)
	out.ensure = func(ctx context.Context) error {
		// A release the last run could not finish is retried now. A failure does not stop the
		// process: the rows stay queued and the next change or start tries again.
		if err := svc.RecoverPendingReleases(ctx); err != nil {
			log.Warn("logistics: some stock releases are still pending")
		}
		return nil
	}
	return out, nil
}
