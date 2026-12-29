package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	grantspg "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	grantsdomain "github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	indesi "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/esi"
	indjobs "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/jobs"
	indpg "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/pgstore"
	indsde "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/sde"
	indweb "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/web"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const (
	// defaultSDEBase is the static data export host. Tables must live on it.
	defaultSDEBase = "https://sde.evetech.net"
	// sdeMaxBytes bounds the recipe table download.
	sdeMaxBytes = 256 << 20
	// sdeMinTimeout: the recipe table is a few megabytes, so a request needs more than the usual
	// ESI timeout.
	sdeMinTimeout = 120 * time.Second
)

// Compile-time proof that industry fits the ports of the modules it plugs into.
var (
	_ grantsapp.Source       = (*indapp.IndustrySource)(nil)
	_ grantsapp.Source       = (*indapp.SkillsSource)(nil)
	_ grantsapp.Purger       = (*indapp.Eraser)(nil)
	_ accapp.WorkspaceEraser = (*indapp.Eraser)(nil)
	_ accapp.RemovalListener = (*indapp.Eraser)(nil)
	_ todayapp.Source        = (*indapp.Attention)(nil)
	_ indapp.Guard           = (*industryGuard)(nil)
	_ indapp.Reservations    = stockReservations{}
	_ indapp.Overviewer      = (*indapp.Service)(nil)
	_ indweb.Console         = (*indapp.Service)(nil)
	_ indapp.IndustryAPI     = (*lateIndustryAPI)(nil)
	_ indapp.SkillsAPI       = (*lateIndustryAPI)(nil)
)

// industryParts is what industry gives accounts and grants, which are built first: its eraser and
// its two sync sources. The sources read ESI and check the grant through values filled in later,
// once the ESI client and the grants service exist; until then they refuse.
type industryParts struct {
	store  *indpg.Store
	eraser *indapp.Eraser
	source *indapp.IndustrySource
	skills *indapp.SkillsSource
	api    *lateIndustryAPI
	guard  *industryGuard
}

// newIndustryParts builds the parts that need only the database and the clock. The eraser is
// always present: deletion works with the module switched off.
func newIndustryParts(db *pg.Pool, clk clock.Clock) *industryParts {
	store := indpg.New(db)
	api, guard := &lateIndustryAPI{}, &industryGuard{}
	return &industryParts{store: store, eraser: indapp.NewEraser(store), api: api, guard: guard,
		source: indapp.NewIndustrySource(api, store, guard, clk),
		skills: indapp.NewSkillsSource(api, store, guard, clk)}
}

// wantsBlueprints and wantsSkills say which grant features are offered: each needs the module and
// its own switch.
func wantsBlueprints(cfg *config.Config) bool {
	return cfg.Industry.Enabled && cfg.Industry.ESISyncEnabled
}
func wantsSkills(cfg *config.Config) bool { return cfg.Industry.Enabled && cfg.Industry.SkillsEnabled }

// offers are the grant features industry adds, each with only the scopes it needs.
func (*industryParts) offers(cfg *config.Config) []grantsdomain.Feature {
	var out []grantsdomain.Feature
	if wantsBlueprints(cfg) {
		out = append(out, grantsdomain.Feature{Name: indapp.IndustryFeature, Scopes: []string{indapp.BlueprintsScope, indapp.JobsScope}})
	}
	if wantsSkills(cfg) {
		out = append(out, grantsdomain.Feature{Name: indapp.SkillsFeature, Scopes: []string{indapp.SkillsScope, indapp.StandingsScope}})
	}
	return out
}

// sources are the sync sources of the offered features.
func (p *industryParts) sources(cfg *config.Config) []grantsapp.Source {
	var out []grantsapp.Source
	if wantsBlueprints(cfg) {
		out = append(out, p.source)
	}
	if wantsSkills(cfg) {
		out = append(out, p.skills)
	}
	return out
}

// syncPlan is the schedule a consent writes with its grant: each source reads its character's
// data every interval of its own. None while the feature is off.
func (p *industryParts) syncPlan(cfg *config.Config) grantspg.SyncPlan {
	plan := grantspg.SyncPlan{}
	if wantsBlueprints(cfg) {
		plan[indapp.IndustryFeature] = []grantspg.Sync{{Source: p.source.Name(), Interval: p.source.Interval()}}
	}
	if wantsSkills(cfg) {
		plan[indapp.SkillsFeature] = []grantspg.Sync{{Source: p.skills.Name(), Interval: p.skills.Interval()}}
	}
	if len(plan) == 0 {
		return nil
	}
	return plan
}

// lateIndustryAPI is industry's ESI reader, bound once the shared client exists. Until then it
// refuses rather than pretend a sync worked.
type lateIndustryAPI struct {
	mu  sync.RWMutex
	api *indesi.API
}

func (l *lateIndustryAPI) bind(api *indesi.API) {
	l.mu.Lock()
	l.api = api
	l.mu.Unlock()
}

func (l *lateIndustryAPI) get() (*indesi.API, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.api == nil {
		return nil, fault.New(fault.Configuration, "industry is not wired")
	}
	return l.api, nil
}

func (l *lateIndustryAPI) Blueprints(ctx context.Context, ch id.Character, token secret.Secret) (indapp.Fetched[indapp.BlueprintObs], error) {
	api, err := l.get()
	if err != nil {
		return indapp.Fetched[indapp.BlueprintObs]{}, err
	}
	return api.Blueprints(ctx, ch, token)
}

func (l *lateIndustryAPI) Jobs(ctx context.Context, ch id.Character, token secret.Secret) (indapp.Fetched[indapp.JobObs], error) {
	api, err := l.get()
	if err != nil {
		return indapp.Fetched[indapp.JobObs]{}, err
	}
	return api.Jobs(ctx, ch, token)
}

func (l *lateIndustryAPI) Skills(ctx context.Context, ch id.Character, token secret.Secret) (indapp.Fetched[indapp.SkillObs], error) {
	api, err := l.get()
	if err != nil {
		return indapp.Fetched[indapp.SkillObs]{}, err
	}
	return api.Skills(ctx, ch, token)
}

func (l *lateIndustryAPI) Standings(ctx context.Context, ch id.Character, token secret.Secret) (indapp.Fetched[indapp.StandingObs], error) {
	api, err := l.get()
	if err != nil {
		return indapp.Fetched[indapp.StandingObs]{}, err
	}
	return api.Standings(ctx, ch, token)
}

// industryGuard answers whether a character still has an active grant with a feature.
type industryGuard struct{ grants *grantsapp.Service }

func (g *industryGuard) Connected(ctx context.Context, ws id.Workspace, ch id.Character, feature string) (bool, error) {
	if g.grants == nil {
		return false, errors.New("grants are not wired")
	}
	views, err := g.grants.List(ctx, authority.Mint(ws))
	if err != nil {
		return false, err
	}
	for _, v := range views {
		if v.Character == ch && v.Status == grantsdomain.Active && slices.Contains(v.Features, feature) {
			return true, nil
		}
	}
	return false, nil
}

// stockReservations adapts the inventory service to the reservations industry declared: it mints
// the actor of the workspace, so industry never imports the inventory module.
type stockReservations struct{ inv *invapp.Service }

func (s stockReservations) Available(ctx context.Context, ws id.Workspace, g inventory.GroupKey) (uint64, error) {
	a, err := s.inv.Available(ctx, authority.Mint(ws), g)
	return a.Available, err
}

func (s stockReservations) Reserve(ctx context.Context, ws id.Workspace, req inventory.ReserveRequest) (id.Reservation, error) {
	r, err := s.inv.Reserve(ctx, authority.Mint(ws), req)
	return r.ID, err
}

func (s stockReservations) Release(ctx context.Context, ws id.Workspace, r id.Reservation) error {
	return s.inv.Release(ctx, authority.Mint(ws), r)
}

func (s stockReservations) Consume(ctx context.Context, ws id.Workspace, r id.Reservation) error {
	return s.inv.Consume(ctx, authority.Mint(ws), r)
}

// industry is the wired module: what it mounts, runs and offers to Today.
type industry struct {
	jobs   []jobs.Registration
	mounts []httpserver.Mount
	// today is industry's source for the Today page; nil with the module off.
	today *indapp.Attention
	// service and fill are the use cases; only tests reach them (export_test.go), because no
	// Discord command asks for a prefill before its gate.
	service *indapp.Service
	fill    *indapp.FillService
	// ensure settles unfinished plans and repairs the schedules; run it at every start.
	ensure func(context.Context) error
}

// wireIndustry completes the module once accounts, grants, inventory and the shared ESI client
// exist. With the module off it registers the two handlers (which do nothing) and mounts nothing.
func wireIndustry(parts *industryParts, db *pg.Pool, cfg *config.Config, opts Options, ident *identity, inv *inventoryModule, clk clock.Clock, log *slog.Logger) (*industry, error) {
	out := &industry{ensure: func(context.Context) error { return nil }}
	if !cfg.Industry.Enabled {
		// A tick already queued is then accepted instead of failing as an unknown job type.
		out.jobs = indjobs.Registrations(nil, nil, log)
		return out, nil
	}
	if inv.stock == nil {
		return nil, errors.New("industry: plans need inventory")
	}
	client, err := opts.esiClient(cfg, clk)
	if err != nil {
		return nil, err
	}
	api := indesi.New(client)
	parts.api.bind(api)

	// A feed that is off stays a nil interface, so its handler does nothing.
	var recipes indjobs.Recipes
	if cfg.Industry.SDERecipesEnabled {
		base := opts.SDEBaseURL
		if base == "" {
			base = defaultSDEBase
		}
		feed, err := indsde.New(indsde.Config{BaseURL: base, Timeout: max(cfg.Eve.RequestTimeout, sdeMinTimeout),
			MaxBytes: sdeMaxBytes, UserAgent: cfg.Eve.UserAgent})
		if err != nil {
			return nil, fmt.Errorf("industry: %w", err)
		}
		recipes = indapp.NewRecipeSync(feed, parts.store, clk)
	}
	var costs indjobs.Costs
	if cfg.Industry.CostDataEnabled {
		costs = indapp.NewCostRefresh(api, parts.store, clk)
	}
	out.jobs = indjobs.Registrations(recipes, costs, log)

	svc := indapp.New(parts.store, stockReservations{inv.stock.Inventory}, clk, id.Random{},
		indapp.Settings{PlansEnabled: cfg.Industry.PlansEnabled}, log)
	out.service = svc
	out.fill = indapp.NewFill(parts.store, svc, clk, id.Random{}, indapp.FillSettings{FormulaCheckedVersion: cfg.Industry.FormulaCheckedVersion})
	out.today = indapp.NewAttention(svc)
	if ident.auth != nil {
		out.mounts = append(out.mounts, indweb.New(ident.auth, svc).Mounts()...)
	}
	out.ensure = func(ctx context.Context) error {
		// A plan left half-made by a crash is settled before anything new runs. A failure here
		// does not stop the process: the plan stays visible as unsettled and the next start
		// tries again.
		if n, err := svc.Recover(ctx); err != nil {
			log.Warn("industry: unfinished plans could not all be settled", "settled", n)
		}
		if err := indjobs.EnsureSchedules(ctx, db, clk.Now(), recipes != nil, costs != nil); err != nil {
			return fmt.Errorf("industry: %w", err)
		}
		return nil
	}
	return out, nil
}
