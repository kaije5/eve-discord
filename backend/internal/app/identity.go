package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	accdiscord "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/discord"
	acceve "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/eve"
	accpg "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/pgstore"
	accsessions "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/sessions"
	accweb "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/web"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	accdomain "github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	grantseve "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/eve"
	grantsjobs "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/jobs"
	grantspg "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	grantsvault "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	grantsweb "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/web"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	grantsdomain "github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/redisq"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisstate"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

const (
	defaultSSOBase     = "https://login.eveonline.com"
	defaultDiscordBase = "https://discord.com/api/v10"
	// DiscordPath is where Discord posts interactions (ADR 0043).
	DiscordPath = "/discord/interactions"
	// confirmTTL is how long a confirmation button stays usable.
	confirmTTL = 5 * time.Minute
)

// identity is the wired accounts and grants modules: what they mount, register and start.
type identity struct {
	mounts []httpserver.Mount
	jobs   []jobs.Registration
	// register publishes the slash commands; nil when no interactions endpoint is served.
	register func(context.Context) error
	// auth checks a browser session for the routes of other modules; nil without the web.
	auth webauth.Authenticator
	// acc, sink and link are what market alerts needs from accounts and Discord.
	acc  *accapp.Service
	sink *discord.Client
	link *marketLink
	// assets is the inventory asset source, bound once the ESI client exists (wireInventory).
	assets *assetsLink
	// trips is the /eve-trips command, bound once logistics is wired and only when it is on.
	trips *lateTrips
	// alerts is the alert commands and notification buttons, bound once market alerts is wired.
	alerts *lateAlerts
	// grants is the grants service, nil with the module off; Today reads it for its source.
	grants *grantsapp.Service
	// recover finishes the cleanup an earlier process left owed (character removals, then grant
	// purges). It runs at start, before the loops, and never stops the start: a row that cannot be
	// finished stays owed for the next start or the next disconnect.
	recover func(ctx context.Context, log *slog.Logger)
	// ensure creates the schedule of the grants maintenance (key rotation and the purge sweep). It
	// runs at start and is safe to repeat.
	ensure func(ctx context.Context) error
}

// wireIdentity builds accounts, grants and the Discord side from the configuration. It touches no
// network; register does, at start.
func wireIdentity(db *pg.Pool, rds *redisx.Client, cfg *config.Config, opts Options, fin *financeParts, col *coloniesParts, con *contractsParts, ind *industryParts, trips *logisticsParts, plan *planningParts, td *todayParts, invp *inventoryParts) (*identity, error) {
	clk := opts.Clock
	if clk == nil {
		clk = clock.System{}
	}
	ssoBase, discordBase := opts.SSOBaseURL, opts.DiscordBaseURL
	if ssoBase == "" {
		ssoBase = defaultSSOBase
	}
	if discordBase == "" {
		discordBase = defaultDiscordBase
	}
	ssoURL, err := url.Parse(ssoBase)
	if err != nil {
		return nil, errors.New("sso: the base URL is not valid")
	}
	discordURL, err := url.Parse(discordBase)
	if err != nil {
		return nil, errors.New("discord: the base URL is not valid")
	}
	ssoClient, err := sso.New(sso.Config{BaseURL: ssoURL, ClientID: cfg.Eve.ClientID, ClientSecret: cfg.Eve.ClientSecret,
		RedirectURI: cfg.Eve.RedirectURI.String(), Scopes: cfg.Eve.Scopes, UserAgent: cfg.Eve.UserAgent, Timeout: cfg.Eve.RequestTimeout}, clk)
	if err != nil {
		return nil, fmt.Errorf("sso: %w", err)
	}
	dc, err := discord.NewClient(discord.Config{BaseURL: discordURL, Token: cfg.Discord.BotToken,
		UserAgent: "DiscordBot (https://github.com/kaije5/eve-discord, go)", Timeout: cfg.Eve.RequestTimeout}, clk)
	if err != nil {
		return nil, fmt.Errorf("discord: %w", err)
	}
	state, err := redisstate.New(rds.Redis(), cfg.Redis.KeyNamespace)
	if err != nil {
		return nil, fmt.Errorf("redis state: %w", err)
	}

	var grants *grantsapp.Service
	var accListeners []accapp.RemovalListener
	// Colonies' eraser and listener are registered even with the module off: deletion must work.
	accErasers := []accapp.WorkspaceEraser{col.eraser, con.eraser, ind.eraser, trips.eraser, plan.eraser, td.eraser}
	accListeners = append(accListeners, col.eraser, con.eraser, ind.eraser, trips.eraser)
	var grantCallback accweb.GrantCallback
	out := &identity{link: &marketLink{}, sink: dc, assets: &assetsLink{}, trips: &lateTrips{}, alerts: &lateAlerts{}}

	// Inventory's deletion hooks work with the module switched off: stock data that exists must go
	// when a workspace, a character or a grant goes.
	invCleanup := invp.eraser
	accErasers = append(accErasers, invCleanup)
	accListeners = append(accListeners, invCleanup)

	grantStore := grantspg.New(db)
	ring, err := grantsvault.FromSecrets(cfg.Security.EncryptionKey, cfg.Security.PreviousEncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("grants: %w", err)
	}
	// A purger is always registered, so a disabled module still clears its data on a disconnect.
	purgers := []grantsapp.Purger{fin.wallet, col.eraser, ind.eraser, invCleanup, con.eraser}
	// The maintenance (re-sealing credentials after a key change, retrying owed purges) needs no
	// grants service, so it is there whatever the grants and import switches say: a credential or an
	// owed purge that exists must still be looked after.
	maint := grantsapp.NewMaintenance(grantsapp.MaintenanceDeps{Store: grantStore, Vault: ring, Purgers: purgers, Clock: clk})
	out.jobs = append(out.jobs, grantsjobs.RotateRegistration(maint))
	out.ensure = func(ctx context.Context) error {
		if cfg.Grants.Enabled {
			// A stored credential whose key this process lacks is a configuration mistake: say so now.
			if err := maint.VerifyKeys(ctx); err != nil {
				return err
			}
		}
		// With grants off the reference has no such schedule; here one is kept while there is a
		// credential or an owed purge, and not created for an empty installation.
		if !cfg.Grants.Enabled {
			work, err := maint.NeedsSchedule(ctx)
			if err != nil || !work {
				return err
			}
		}
		if err := grantsjobs.EnsureSchedule(ctx, db, clk.Now()); err != nil {
			return fmt.Errorf("grants: %w", err)
		}
		return nil
	}
	if cfg.Grants.Enabled {
		// Feature modules add their offers and sources here as they are ported.
		var offers []grantsdomain.Feature
		var sources []grantsapp.Source
		if cfg.Inventory.Enabled {
			offers = append(offers, grantsdomain.Feature{Name: invapp.AssetsFeature, Scopes: []string{invapp.AssetsScope}})
			sources = append(sources, out.assets)
		}
		if fin.importing {
			offers = append(offers, grantsdomain.Feature{Name: fin.wallet.Feature(), Scopes: []string{fin.wallet.Scope()}})
			sources = append(sources, fin.wallet)
		}
		if cfg.Colonies.Enabled {
			offers = append(offers, col.offer())
			sources = append(sources, col.source)
		}
		importsContracts := cfg.Contracts.Enabled && cfg.Contracts.ImportsEnabled
		if importsContracts {
			offers = append(offers, con.offer())
			sources = append(sources, con.source)
		}
		offers = append(offers, ind.offers(cfg)...)
		sources = append(sources, ind.sources(cfg)...)
		grantStore.WithSyncPlan(mergePlans(fin.syncPlan(), col.syncPlan(cfg.Colonies.Enabled), inventorySyncPlan(cfg.Inventory.Enabled), con.syncPlan(importsContracts), ind.syncPlan(cfg)))
		features, err := grantsdomain.NewFeatures(offers)
		if err != nil {
			return nil, fmt.Errorf("grants: %w", err)
		}
		keys, err := jobs.NewKeys(cfg.Redis.KeyNamespace)
		if err != nil {
			return nil, fmt.Errorf("grants: %w", err)
		}
		grants = grantsapp.New(grantsapp.Deps{Store: grantStore, Vault: ring, Characters: grantStore, SSO: grantseve.NewSSO(ssoClient),
			Secrets: grantseve.Secrets{}, OneTime: state, Leases: leaseBridge{redisq.NewLeases(rds.Redis(), keys)}, Clock: clk,
			Features: features, Sources: sources, Purgers: purgers, StateTTL: cfg.Security.OAuthStateTTL})
		out.grants = grants
		col.guard.grants = grants
		con.guard.grants = grants
		ind.guard.grants = grants
		accListeners = append(accListeners, grants)
		accErasers = append(accErasers, grants)
		out.jobs = append(out.jobs, grantsjobs.SyncRegistration(grants))
	}

	// The finance eraser and removal hook run whatever the switches say: data of a module that was
	// switched off must still go when its workspace or character does.
	accListeners = append(accListeners, fin.eraser)
	accErasers = append(accErasers, fin.eraser)

	acc := accapp.New(accapp.Deps{Store: accpg.New(db, id.Random{}), OneTime: state, Sessions: accsessions.New(state), Counter: state,
		Identity: acceve.NewIdentity(ssoClient), Secrets: acceve.Secrets{}, Sink: dc, Alerts: out.link, Clock: clk,
		WorkspaceErasers: accErasers, UserErasers: []accapp.UserEraser{out.link}, Listeners: accListeners}, accapp.Config{
		StateTTL: cfg.Security.OAuthStateTTL, SessionTTL: cfg.Web.SessionTTL, CommandsPerMinute: int(cfg.Security.CommandRateLimitPerMinute),
		SignInPerMinute: int(cfg.Web.SignInPerAddressPerMinute), Scopes: cfg.Eve.Scopes})
	out.acc, out.link.acc = acc, acc
	// The Rust backend finished removals at start and swept purges hourly. A cutover carries those
	// rows forward (ADR 0044), so this process finishes them at its own start.
	out.recover = func(ctx context.Context, log *slog.Logger) {
		if err := acc.RunPendingRemovals(ctx); err != nil {
			log.Warn("pending character-removal cleanup did not finish; it stays owed")
		}
		// With grants off there is no service, but the owed purges are the maintenance's to finish.
		if err := maint.SweepPurges(ctx); err != nil {
			log.Warn("pending grant purges did not finish; they stay owed")
		}
	}

	if cfg.Web.Enabled {
		if grants != nil {
			grantCallback = grantCallbackBridge{acc: acc, grants: grants}
		}
		origin := *cfg.App.PublicBaseURL
		origin.Path, origin.RawQuery, origin.Fragment = "", "", ""
		web := accweb.New(acc, accweb.Settings{PublicOrigin: strings.TrimSuffix(origin.String(), "/"), Secure: origin.Scheme == "https",
			CallbackPath: cfg.Eve.RedirectURI.Path, TrustedProxies: cfg.Web.TrustedProxies, Modules: accweb.Modules{
				Grants: cfg.Grants.Enabled, Inventory: cfg.Inventory.Enabled, Contracts: cfg.Contracts.Enabled, Logistics: cfg.Logistics.Enabled,
				Finance: cfg.Finance.Enabled, Today: true, Industry: cfg.Industry.Enabled, Colonies: cfg.Colonies.Enabled, Planning: cfg.Planning.Enabled}}, grantCallback)
		out.auth = web
		out.mounts = append(out.mounts, web.Mounts()...)
		if grants != nil {
			out.mounts = append(out.mounts, grantsweb.New(web, grants).Mounts()...)
		}
	}

	if key := cfg.Discord.PublicKey; key != nil {
		nonce := func() (string, error) { return id.Random{}.Hex(), nil }
		router := accdiscord.New(acc, state, nonce, confirmTTL).WithExtension(out.trips).WithExtension(out.alerts)
		if cfg.Web.Enabled {
			router.WithDashboard(dashboardLink(cfg.App.PublicBaseURL))
		}
		out.mounts = append(out.mounts, httpserver.Mount{Pattern: DiscordPath, Handler: discord.NewInteractionHandler(key, router, clk)})
		appID, guild := fmt.Sprint(cfg.Discord.ApplicationID), ""
		if cfg.Discord.DevGuildID != 0 {
			guild = fmt.Sprint(cfg.Discord.DevGuildID)
		}
		out.register = func(ctx context.Context) error {
			// Asked now, not when the router was built: logistics binds its command after identity.
			return dc.RegisterCommands(ctx, appID, guild, router.Registered())
		}
	}
	return out, nil
}

// leaseBridge adapts the job engine's leases to the grants port, which names its own lease type.
type leaseBridge struct{ l jobs.Leaser }

func (b leaseBridge) Acquire(ctx context.Context, name string, ttl time.Duration) (grantsapp.Lease, bool, error) {
	lease, ok, err := b.l.Acquire(ctx, name, ttl)
	if err != nil || !ok {
		return nil, ok, err
	}
	return releasing{lease}, true, nil
}

// releasing hides whether the lease was still held when it was released: a lease that expired is
// not an error for the grants use cases, which fence every write by generation anyway.
type releasing struct{ jobs.Lease }

func (r releasing) Release(ctx context.Context) error {
	_, err := r.Lease.Release(ctx)
	return err
}

// grantCallbackBridge is the grants half of the shared OAuth callback (ADR 0029): it resolves the
// browser session to its workspace and finishes the consent for that workspace only.
type grantCallbackBridge struct {
	acc    *accapp.Service
	grants *grantsapp.Service
}

func (g grantCallbackBridge) OwnsState(state string) bool { return g.grants.OwnsState(state) }

func (g grantCallbackBridge) Finish(ctx context.Context, session, state, code string) (string, error) {
	var ws id.Workspace // zero: no usable session; the consent then refuses with the session message
	if session != "" {
		w, err := g.acc.SessionWorkspace(ctx, session)
		var de *accdomain.Error
		switch {
		case err == nil:
			ws = w
		case errors.As(err, &de) && !de.IsStore():
		default:
			return "", err
		}
	}
	err := g.grants.FinishConsent(ctx, ws, state, code)
	var rej *grantsdomain.Rejection
	if errors.As(err, &rej) {
		return rej.Message, fmt.Errorf("%w", accweb.ErrGrantRejected)
	}
	return "", err
}

// mergePlans joins the sync plans of the modules; each feature belongs to one module.
func mergePlans(plans ...grantspg.SyncPlan) grantspg.SyncPlan {
	var out grantspg.SyncPlan
	for _, p := range plans {
		for feature, syncs := range p {
			if out == nil {
				out = grantspg.SyncPlan{}
			}
			out[feature] = syncs
		}
	}
	return out
}

// inventorySyncPlan is the schedule a consent of the assets feature writes with its grant: the
// source reads the character's assets every sync interval. None while the module is off.
func inventorySyncPlan(enabled bool) grantspg.SyncPlan {
	if !enabled {
		return nil
	}
	return grantspg.SyncPlan{invapp.AssetsFeature: {{Source: invapp.SourceName, Interval: invapp.SyncInterval}}}
}

// dashboardLink is the address /eve-dashboard shows: the origin of the public address and /app/. The
// routes live at the root of the origin, so a path, query, fragment or user information in the
// configured address must not reach the link.
func dashboardLink(public *url.URL) string {
	return (&url.URL{Scheme: public.Scheme, Host: public.Host, Path: "/app/"}).String()
}
