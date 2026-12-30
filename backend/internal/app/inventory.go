package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	invesi "github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/esi"
	invpg "github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/pgstore"
	invweb "github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/web"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// assetsLink is the asset source the grants module is given before the ESI client exists: grants is
// built with identity, the client with market data. It is bound once, before anything is served;
// an unbound link refuses a sync rather than pretending it worked.
type assetsLink struct {
	mu  sync.RWMutex
	src *invapp.AssetsSource
}

func (*assetsLink) Name() string    { return invapp.SourceName }
func (*assetsLink) Feature() string { return invapp.AssetsFeature }

// Interval is how often the assets are read: the source's own, known before it is bound.
func (*assetsLink) Interval() time.Duration { return invapp.SyncInterval }

func (l *assetsLink) bind(src *invapp.AssetsSource) {
	l.mu.Lock()
	l.src = src
	l.mu.Unlock()
}

func (l *assetsLink) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	l.mu.RLock()
	src := l.src
	l.mu.RUnlock()
	if src == nil {
		return grantsync.Report{}, fault.New(fault.PermanentInfra, "the asset source is not wired")
	}
	return src.Sync(ctx, a, ch, token)
}

// inventoryParts is what inventory gives accounts and contracts, which are built around it: the
// eraser (it works with the module off) and the observation reader contracts uses for assets. The
// stores of inventory are built here and nowhere else.
type inventoryParts struct {
	eraser       *invapp.Eraser
	observations *invapp.Observations
}

func newInventoryParts(db *pg.Pool) *inventoryParts {
	store := invpg.New(db)
	return &inventoryParts{eraser: invapp.NewEraser(store), observations: invapp.NewObservations(store)}
}

// inventoryModule is the wired inventory module: the stock routes and the stock capabilities the
// reservation consumers of later waves are handed.
type inventoryModule struct {
	mounts []httpserver.Mount
	stock  *Stock
	// console is the stock overview, which other modules read through their own interfaces.
	console *invapp.Console
	// observations reads the character asset observations; nil with the module off.
	observations *invapp.Observations
}

// wireInventory builds the stock console, binds the asset source and exposes the reservation
// service. It touches no network. The deletion hooks do not depend on it: wireIdentity registers
// them whether or not the module is switched on.
func wireInventory(parts *inventoryParts, db *pg.Pool, cfg *config.Config, ident *identity, mk *market, clk clock.Clock) (*inventoryModule, error) {
	if !cfg.Inventory.Enabled {
		return &inventoryModule{}, nil
	}
	if ident.auth == nil {
		return nil, errors.New("inventory: the stock routes need the web interface")
	}
	store := invpg.New(db)
	// The catalog and the category lookup are read through the market data module's ports, never
	// from its tables.
	ident.assets.bind(invapp.NewAssetsSource(invesi.NewAssets(mk.esi), mk.catalog, store, clk))
	console := invapp.NewConsole(store, mk.catalog, clk, cfg.Inventory.ReservationsEnabled)
	return &inventoryModule{
		mounts:  invweb.New(ident.auth, console).Mounts(),
		stock:   NewStock(store, clk, id.Random{}, cfg.Inventory.ReservationsEnabled),
		console: console, observations: parts.observations,
	}, nil
}
