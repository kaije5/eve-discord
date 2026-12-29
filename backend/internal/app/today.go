package app

import (
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	todaypg "github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/pgstore"
	todayweb "github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/web"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Compile-time proof that Today's consumers and providers meet: the eraser fits accounts' port, the
// service fits the routes, and every module's source fits the interface Today declared.
var (
	_ accapp.WorkspaceEraser = (*todayapp.Eraser)(nil)
	_ todayweb.Console       = (*todayapp.Service)(nil)
	_ todayapp.SnoozeStore   = (*todaypg.Store)(nil)
	_ todayapp.Source        = (*grantsapp.Attention)(nil)
	_ grantsapp.Lister       = (*grantsapp.Service)(nil)
)

// todayParts is what Today gives accounts, which is built first: its eraser. It exists whatever the
// switches say, so deletion works with every module off.
type todayParts struct {
	store  *todaypg.Store
	eraser *todayapp.Eraser
}

func newTodayParts(db *pg.Pool) *todayParts {
	store := todaypg.New(db)
	return &todayParts{store: store, eraser: todayapp.NewEraser(store)}
}

// today is the wired module.
type today struct {
	mounts []httpserver.Mount
	// service is the Today console. Only tests reach it.
	service *todayapp.Service
}

// wireToday builds the aggregator over the sources of the modules that are on, in the order Today
// has always listed them. Today has no switch: it exists whenever the web does, and shows what is on.
func wireToday(parts *todayParts, ident *identity, col *colonies, con *contracts, trips *logistics, ind *industry, plan *planning, clk clock.Clock) (*today, error) {
	var sources []todayapp.Source
	if col.today != nil {
		sources = append(sources, col.today)
	}
	if con.today != nil {
		sources = append(sources, con.today)
	}
	if trips.today != nil {
		sources = append(sources, trips.today)
	}
	if ind.today != nil {
		sources = append(sources, ind.today)
	}
	if plan.today != nil {
		sources = append(sources, plan.today)
	}
	if ident.grants != nil {
		sources = append(sources, grantsapp.NewAttention(ident.grants))
	}
	seen := map[string]bool{}
	for _, s := range sources {
		if seen[s.Module()] {
			return nil, errors.New("today: two sources are named " + s.Module())
		}
		seen[s.Module()] = true
	}
	out := &today{service: todayapp.New(sources, parts.store, clk)}
	if ident.auth != nil {
		out.mounts = todayweb.New(ident.auth, out.service).Mounts()
	}
	return out, nil
}
