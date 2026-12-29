package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kmarket "github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	accdomain "github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	conesi "github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/esi"
	conjobs "github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/jobs"
	conpg "github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/pgstore"
	conweb "github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/web"
	conapp "github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	grantspg "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	grantsdomain "github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	invpg "github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/pgstore"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	marketapp "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Compile-time proof that contracts fits the ports of the modules it plugs into, and that the
// providers it consumes satisfy the interfaces it declares.
var (
	_ grantsapp.Source       = (*conapp.Source)(nil)
	_ grantsapp.Purger       = (*conapp.Eraser)(nil)
	_ accapp.WorkspaceEraser = (*conapp.Eraser)(nil)
	_ accapp.RemovalListener = (*conapp.Eraser)(nil)
	_ todayapp.Source        = (*conapp.Attention)(nil)
	_ conapp.Directory       = directory{}
	_ conapp.Policy          = contractsPolicy{}
	_ conapp.Guard           = (*contractsGuard)(nil)
	_ conapp.Demand          = (*marketapp.Demand)(nil)
	_ conapp.Depth           = (*marketapp.DepthReader)(nil)
	_ conapp.Assets          = (*invapp.Observations)(nil)
	_ conapp.Stock           = (*invapp.Service)(nil)
	_ conweb.Console         = (*conapp.Service)(nil)
	_ conapp.Overviewer      = (*conapp.Service)(nil)
)

// contractsParts is what contracts gives accounts and grants, which are built first: its erasers
// and its sync source. Everything that comes from modules built later (market data, the ESI
// client, the grants service) is a late binding that refuses until it is filled in, before the
// process serves anything.
type contractsParts struct {
	store     *conpg.Store
	publisher *conapp.DemandPublisher
	eraser    *conapp.Eraser
	source    *conapp.Source
	api       *lateContractsAPI
	guard     *contractsGuard
	demand    *lateDemand
	catalog   *lateCatalog
}

// newContractsParts builds the parts that need only the database and the clock. The eraser and the
// purger are always present: deletion works with the module switched off.
func newContractsParts(db *pg.Pool, clk clock.Clock) *contractsParts {
	store := conpg.New(db, id.Random{})
	p := &contractsParts{store: store, api: &lateContractsAPI{}, guard: &contractsGuard{}, demand: &lateDemand{}, catalog: &lateCatalog{}}
	p.publisher = conapp.NewDemandPublisher(store, p.demand, p.catalog, clk)
	p.eraser = conapp.NewEraser(store, p.publisher)
	p.source = conapp.NewSource(p.api, store, p.guard, clk, p.publisher)
	return p
}

// offer is the grant feature contracts adds when it is switched on.
func (*contractsParts) offer() grantsdomain.Feature {
	return grantsdomain.Feature{Name: conapp.Feature, Scopes: []string{conapp.Scope}}
}

// syncPlan is the schedule a consent of the contracts feature writes with its grant. None while the
// module or its imports are off.
func (c *contractsParts) syncPlan(enabled bool) grantspg.SyncPlan {
	if !enabled {
		return nil
	}
	return grantspg.SyncPlan{conapp.Feature: {{Source: c.source.Name(), Interval: c.source.Interval()}}}
}

// lateContractsAPI is contracts' ESI reader, bound once the shared client exists.
type lateContractsAPI struct{ api conapp.API }

func (l *lateContractsAPI) Contracts(ctx context.Context, ch id.Character, token secret.Secret) (conapp.Fetched, error) {
	if l.api == nil {
		return conapp.Fetched{}, fault.New(fault.Configuration, "contracts are not wired")
	}
	return l.api.Contracts(ctx, ch, token)
}

func (l *lateContractsAPI) Items(ctx context.Context, ch id.Character, contractID uint64, token secret.Secret) ([]conapp.RawItem, bool, error) {
	if l.api == nil {
		return nil, false, fault.New(fault.Configuration, "contracts are not wired")
	}
	return l.api.Items(ctx, ch, contractID, token)
}

// lateDemand is market data's demand port, bound once market data is wired.
type lateDemand struct{ d conapp.Demand }

func (l *lateDemand) ReplaceHolds(ctx context.Context, prefix string, holds []kmarket.Hold) ([]string, error) {
	if l.d == nil {
		return nil, errors.New("market demand is not wired")
	}
	return l.d.ReplaceHolds(ctx, prefix, holds)
}

// lateCatalog is the static-data catalog, bound once market data is wired.
type lateCatalog struct{ c conapp.Catalog }

func (l *lateCatalog) ItemName(ctx context.Context, t id.Type) (string, bool, error) {
	if l.c == nil {
		return "", false, errors.New("the catalog is not wired")
	}
	return l.c.ItemName(ctx, t)
}

func (l *lateCatalog) Station(ctx context.Context, station uint64) (string, id.Region, bool, error) {
	if l.c == nil {
		return "", 0, false, errors.New("the catalog is not wired")
	}
	return l.c.Station(ctx, station)
}

// contractsGuard answers whether a character still has an active grant with the contracts feature.
type contractsGuard struct{ grants *grantsapp.Service }

func (g *contractsGuard) Connected(ctx context.Context, ws id.Workspace, ch id.Character) (bool, error) {
	if g.grants == nil {
		return false, errors.New("grants are not wired")
	}
	views, err := g.grants.List(ctx, authority.Mint(ws))
	if err != nil {
		return false, err
	}
	for _, v := range views {
		if v.Character == ch && v.Status == grantsdomain.Active && slices.Contains(v.Features, conapp.Feature) {
			return true, nil
		}
	}
	return false, nil
}

// contractsPolicy answers contracts' questions about a user's notifications from accounts.
type contractsPolicy struct{ acc *accapp.Service }

func (p contractsPolicy) Permission(ctx context.Context, user id.DiscordUser) (conapp.Permission, error) {
	v, err := p.acc.NotificationPermission(ctx, user)
	if err != nil {
		return 0, fault.Wrap(fault.TransientInfra, "the notification permission could not be read", err)
	}
	switch v {
	case accapp.NoConsent:
		return conapp.NoConsent, nil
	case accapp.Allowed:
		return conapp.Allowed, nil
	case accapp.Blocked:
		return conapp.Blocked, nil
	}
	return 0, fault.New(fault.PermanentInfra, "unknown notification permission")
}

func (p contractsPolicy) Block(ctx context.Context, user id.DiscordUser, reason conapp.BlockReason, at clock.Millis) error {
	code := accdomain.CodeOther
	switch reason {
	case conapp.BlockedByUser:
		code = accdomain.CodeBlocked
	case conapp.AppUninstalled:
		code = accdomain.CodeAppUninstalled
	}
	if err := p.acc.BlockDelivery(ctx, user, code, at); err != nil {
		return fault.Wrap(fault.TransientInfra, "the delivery block could not be recorded", err)
	}
	return nil
}

// contracts is the wired module: what it mounts, runs and offers to Today.
type contracts struct {
	jobs   []jobs.Registration
	mounts []httpserver.Mount
	// today is contracts' source for the Today page; nil with the module off.
	today *conapp.Attention
	// service is the obligations console; nil with the module off.
	service *conapp.Service
	// ensure repairs the reminder schedule; run it at every start.
	ensure func(context.Context) error
}

// wireContracts completes the module once accounts, grants, market data, inventory and the shared
// ESI client exist. The late bindings of the erasers are filled in whatever the switches say, so
// deletion works with the module off. With the module off it registers the tick handler (which
// does nothing) and mounts nothing.
func wireContracts(parts *contractsParts, db *pg.Pool, cfg *config.Config, opts Options, ident *identity, mk *market, inv *inventoryModule, clk clock.Clock, log *slog.Logger) (*contracts, error) {
	parts.demand.d = mk.demand
	parts.catalog.c = mk.catalog
	out := &contracts{ensure: func(context.Context) error { return nil }}
	// The tick handler is registered with the module off too, as a runner that does nothing: a tick
	// already queued is then accepted instead of failing as an unknown job type.
	enabled := cfg.Contracts.Enabled
	runner := conapp.NewReminderRunner(parts.store, clk, ident.sink, contractsPolicy{ident.acc}, directory{ident.acc}, enabled && cfg.Contracts.RemindersEnabled)
	var repair conjobs.Repairer
	if enabled {
		repair = parts.publisher
	}
	out.jobs = append(out.jobs, conjobs.Registration(runner, repair, log))
	if !enabled {
		return out, nil
	}
	client, err := opts.esiClient(cfg, clk)
	if err != nil {
		return nil, err
	}
	parts.api.api = conesi.New(client)
	deps := conapp.Deps{Store: parts.store, Clock: clk, Depth: mk.depth, Catalog: mk.catalog, Publisher: parts.publisher,
		Options: conapp.Options{Enabled: true, ImportsEnabled: cfg.Contracts.ImportsEnabled, RemindersEnabled: cfg.Contracts.RemindersEnabled}}
	if cfg.Inventory.Enabled && inv.stock != nil {
		deps.Assets = invapp.NewObservations(invpg.New(db))
		deps.Stock = inv.stock.Inventory
	}
	svc := conapp.NewService(deps)
	out.service = svc
	out.today = conapp.NewAttention(svc, clk)
	if ident.auth != nil {
		out.mounts = append(out.mounts, conweb.New(ident.auth, svc).Mounts()...)
	}
	out.ensure = func(ctx context.Context) error {
		if err := conjobs.EnsureSchedule(ctx, db, clk.Now()); err != nil {
			return fmt.Errorf("contracts: %w", err)
		}
		return nil
	}
	return out, nil
}
