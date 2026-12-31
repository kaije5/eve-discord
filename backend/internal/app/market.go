package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	accdomain "github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	alertsdiscord "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/discord"
	alertsjobs "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/jobs"
	alertspg "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/pgstore"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	marketesi "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/esi"
	marketjobs "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/jobs"
	marketpg "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	marketsde "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/sde"
	marketapp "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/sdeexport"
)

const (
	defaultESIBase = "https://esi.evetech.net"
	// historyRefresh is how often a market's daily history is asked for: ESI refreshes it once a day.
	historyRefresh = 24 * time.Hour
	// esiMaxBody bounds one ESI response; a full page of 1,000 orders is a few hundred kilobytes.
	esiMaxBody = 8 << 20
)

// sdeHost is the static data export host the catalog refresh reads when Options names none. It is a
// variable so that the tests of this package (sde_host_test.go) can replace it: the refresh is due
// at every start, so a test that started the application with the real host would download the
// export.
var sdeHost = defaultSDEBase

// scheduleCatalogRefresh says whether start-up schedules the catalog refresh. It is always true in
// production. The tests of this package turn it off (sde_host_test.go) because the schedule is due
// at once and the refresh would replace the catalog those tests seed; the tests of the refresh turn
// it back on.
var scheduleCatalogRefresh = true

// marketLink joins accounts and market alerts, which need each other: accounts asks how many
// alerts a workspace has and tells alerts to erase a user, alerts asks accounts whether a user may
// be sent a message. Accounts is built first with the link; the link is filled in once alerts
// exists, before the process serves anything. An unfilled link refuses rather than answers.
type marketLink struct {
	acc    *accapp.Service
	alerts *alertsapp.Service
	eraser *alertsapp.Eraser
}

func (*marketLink) Module() string { return "market-alerts" }

// ActiveAlerts implements accounts' AlertCounter. Alerts belong to a Discord user, a workspace to
// whoever attached one, so the count goes through the workspace's own view.
func (l *marketLink) ActiveAlerts(ctx context.Context, ws id.Workspace) (uint32, error) {
	if l.acc == nil || l.alerts == nil {
		return 0, fault.New(fault.PermanentInfra, "alerts are not wired")
	}
	view, err := l.acc.WorkspaceView(ctx, authority.Mint(ws), ws)
	if err != nil {
		return 0, fault.Wrap(fault.TransientInfra, "the workspace could not be read", err)
	}
	if view.Discord == nil {
		return 0, nil
	}
	return l.alerts.ActiveCount(ctx, *view.Discord)
}

// EraseUser implements accounts' UserEraser.
func (l *marketLink) EraseUser(ctx context.Context, user id.DiscordUser) (uint64, error) {
	if l.eraser == nil {
		return 0, fault.New(fault.PermanentInfra, "alerts are not wired")
	}
	return l.eraser.EraseUser(ctx, user)
}

// policy answers alerts' questions about a user from accounts.
type policy struct{ acc *accapp.Service }

func permissionOf(p accapp.NotificationPermission) (alertsapp.Permission, error) {
	switch p {
	case accapp.NoConsent:
		return alertsapp.NoConsent, nil
	case accapp.Allowed:
		return alertsapp.Allowed, nil
	case accapp.Blocked:
		return alertsapp.Blocked, nil
	}
	return 0, fault.New(fault.PermanentInfra, "unknown notification permission")
}

func (p policy) Permission(ctx context.Context, user id.DiscordUser) (alertsapp.Permission, error) {
	v, err := p.acc.NotificationPermission(ctx, user)
	if err != nil {
		return 0, fault.Wrap(fault.TransientInfra, "the notification permission could not be read", err)
	}
	return permissionOf(v)
}

func blockCode(r alertsapp.BlockReason) accdomain.DeliveryCode {
	switch r {
	case alertsapp.BlockedByUser:
		return accdomain.CodeBlocked
	case alertsapp.AppUninstalled:
		return accdomain.CodeAppUninstalled
	}
	return accdomain.CodeOther
}

func (p policy) Block(ctx context.Context, user id.DiscordUser, reason alertsapp.BlockReason, at clock.Millis) error {
	if err := p.acc.BlockDelivery(ctx, user, blockCode(reason), at); err != nil {
		return fault.Wrap(fault.TransientInfra, "the delivery block could not be recorded", err)
	}
	return nil
}

// market is the wired market data and market alerts modules.
type market struct {
	jobs []jobs.Registration
	// reconcile repairs the demand and the schedules from what is stored; run it at every start.
	reconcile func(context.Context) error
	// esi and catalog are shared with the modules that read the same upstream or the same static
	// data through ports of their own (inventory).
	esi     *esi.Client
	catalog *marketpg.Store
	// demand and depth are market data's capabilities for the modules that declare markets they need
	// (contracts) and read order ladders.
	demand *marketapp.Demand
	depth  *marketapp.DepthReader
	// hubs is the hub price and demand adapter planning's build trees use.
	hubs *HubMarkets
}

// wireMarket builds market data and market alerts. It touches no network: reconcile does the
// database work and the ESI client only connects when a collection job runs.
func wireMarket(db *pg.Pool, cfg *config.Config, opts Options, ident *identity, clk clock.Clock, log *slog.Logger) (*market, error) {
	client, err := opts.esiClient(cfg, clk)
	if err != nil {
		return nil, err
	}
	ids := jobs.RandomIDs{}
	dataStore := marketpg.New(db, marketapp.Planner{OrdersInterval: cfg.Market.OrdersRefresh, HistoryInterval: historyRefresh})
	source := marketesi.New(client)
	// Events are published: the alerts below consume them.
	orders := marketapp.NewOrdersCollector(dataStore, source, clk, ids, true, log)
	history := marketapp.NewHistoryCollector(dataStore, source, clk, ids, cfg.Market.SupportedPeriodsDays, true)
	reader := marketapp.NewReader(dataStore, clk, cfg.Market.FreshnessLimit)
	// The catalog refresh reads the static data export; no request is made until its job runs.
	sdeBase := opts.SDEBaseURL
	if sdeBase == "" {
		sdeBase = sdeHost
	}
	catalogSource, err := marketsde.New(sdeexport.Config{BaseURL: sdeBase, Timeout: max(cfg.Eve.RequestTimeout, sdeMinTimeout),
		MaxBytes: sdeMaxBytes, UserAgent: cfg.Eve.UserAgent})
	if err != nil {
		return nil, err
	}
	catalog := marketapp.NewCatalogImporter(dataStore, catalogSource, clk)
	demand := marketapp.NewDemand(dataStore, clk)

	alertStore := alertspg.New(db, ids)
	sync := alertsapp.NewDemandSync(alertStore, demand)
	pol := policy{acc: ident.acc}
	evaluator := alertsapp.NewEvaluator(alertStore, reader, pol, sync, clk, log)
	service := alertsapp.NewService(alertsapp.ServiceDeps{Store: alertStore, Demand: demand, Sync: sync, Catalog: dataStore, Clock: clk, IDs: ids,
		Prices: reader, Policy: pol, Search: catalogSearch{dataStore}, Actions: alertStore},
		alertsapp.Settings{Cooldown: cfg.Market.AlertCooldown, MaxPerUser: cfg.Market.MaxAlertsPerUser, PeriodsDays: cfg.Market.SupportedPeriodsDays,
			DefaultRegion: id.Region(cfg.Market.DefaultRegionID)})
	delivery := alertsapp.NewDelivery(alertsapp.DeliveryDeps{Store: alertStore, Catalog: dataStore, Policy: pol, Sink: ident.sink, Clock: clk, Log: log})
	ident.link.alerts = service
	ident.alerts.a = alertsdiscord.New(service)
	ident.link.eraser = alertsapp.NewEraser(alertStore, demand, clk)

	depth := marketapp.NewDepthReader(dataStore, dataStore, clk, cfg.Market.FreshnessLimit)
	m := &market{esi: client, catalog: dataStore, demand: demand, depth: depth, hubs: NewHubMarkets(demand, depth, dataStore), reconcile: func(ctx context.Context) error {
		if _, err := sync.Reconcile(ctx); err != nil {
			return fmt.Errorf("market alerts: %w", err)
		}
		report, err := demand.Reconcile(ctx)
		if err != nil {
			return fmt.Errorf("market data: %w", err)
		}
		log.Info("market schedules reconciled", "created", report.Created, "removed", report.Removed)
		// The catalog refresh is due at every start; the stored fingerprint makes it cheap.
		if scheduleCatalogRefresh {
			if err := marketjobs.EnsureSyncSchedule(ctx, db, clk.Now(), cfg.Market.SDESyncInterval); err != nil {
				return fmt.Errorf("market data: %w", err)
			}
		}
		return nil
	}}
	m.jobs = append(m.jobs, marketjobs.SyncRegistration(catalog, log), marketjobs.OrdersRegistration(orders), marketjobs.HistoryRegistration(history))
	m.jobs = append(m.jobs, alertsjobs.Registrations(evaluator, delivery)...)
	return m, nil
}

// stationSearcher is the part of market data's catalog the default hubs need.
type stationSearcher interface {
	SearchStations(ctx context.Context, text string, limit int) ([]marketpg.Hit, error)
}

// stationSearchLimit is how many stations one name may bring back. Stations whose name starts with
// the text sort first, and a default hub's name starts at most a few of them.
const stationSearchLimit = 25

// treeCatalog gives the tree the stations of the static data by name, for the default hubs.
type treeCatalog struct{ s stationSearcher }

func (t treeCatalog) FindStations(ctx context.Context, name string) ([]planapp.StationHit, error) {
	got, err := t.s.SearchStations(ctx, name, stationSearchLimit)
	if err != nil {
		return nil, err
	}
	out := make([]planapp.StationHit, len(got))
	for i, h := range got {
		out[i] = planapp.StationHit{ID: h.ID, Name: h.Name}
	}
	return out, nil
}

// nameCatalog is the part of market data's catalog the build planner's names need.
type nameCatalog interface {
	TypeNames(ctx context.Context, types []id.Type) (map[id.Type]string, error)
	StationNames(ctx context.Context, stations []uint64) (map[uint64]string, error)
	RegionNames(ctx context.Context, regions []id.Region) (map[id.Region]string, error)
	SearchItems(ctx context.Context, text string, limit int) ([]marketpg.Hit, error)
	SearchStations(ctx context.Context, text string, limit int) ([]marketpg.Hit, error)
}

// planningNames gives the planning web adapter the catalog names, in its own shapes, so planning
// never imports market data.
type planningNames struct{ c nameCatalog }

var _ planapp.Names = planningNames{}

func (n planningNames) TypeNames(ctx context.Context, types []id.Type) (map[id.Type]string, error) {
	return n.c.TypeNames(ctx, types)
}

func (n planningNames) StationNames(ctx context.Context, stations []uint64) (map[uint64]string, error) {
	return n.c.StationNames(ctx, stations)
}

func (n planningNames) RegionNames(ctx context.Context, regions []id.Region) (map[id.Region]string, error) {
	return n.c.RegionNames(ctx, regions)
}

func nameHits(got []marketpg.Hit, err error) ([]planapp.NameHit, error) {
	if err != nil {
		return nil, err
	}
	out := make([]planapp.NameHit, len(got))
	for i, h := range got {
		out[i] = planapp.NameHit{ID: h.ID, Name: h.Name}
	}
	return out, nil
}

func (n planningNames) SearchItems(ctx context.Context, text string, limit int) ([]planapp.NameHit, error) {
	return nameHits(n.c.SearchItems(ctx, text, limit))
}

func (n planningNames) SearchStations(ctx context.Context, text string, limit int) ([]planapp.NameHit, error) {
	return nameHits(n.c.SearchStations(ctx, text, limit))
}
