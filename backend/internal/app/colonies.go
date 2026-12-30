package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	accapp "github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	accdomain "github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	colesi "github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/esi"
	coljobs "github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/jobs"
	colpg "github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/pgstore"
	colweb "github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/web"
	colapp "github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	coldomain "github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	grantspg "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	grantsdomain "github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Compile-time proof that colonies fits the ports of the modules it plugs into.
var (
	_ grantsapp.Source           = (*colapp.Source)(nil)
	_ grantsapp.Purger           = (*colapp.Eraser)(nil)
	_ accapp.WorkspaceEraser     = (*colapp.Eraser)(nil)
	_ accapp.RemovalListener     = (*colapp.Eraser)(nil)
	_ todayapp.Source            = (*colapp.Attention)(nil)
	_ colapp.Directory           = directory{}
	_ colapp.Policy              = coloniesPolicy{}
	_ colapp.Guard               = (*grantGuard)(nil)
	_ colweb.Console             = (*colapp.Service)(nil)
	_ colapp.Overviewer          = (*colapp.Service)(nil)
	_ interface{ Name() string } = (*colapp.Source)(nil)
)

// coloniesParts is what colonies gives accounts and grants, which are built first: its erasers and
// its sync source. The source reads ESI and checks the grant through values filled in later, once
// the ESI client and the grants service exist; until then it refuses.
type coloniesParts struct {
	store  *colpg.Store
	eraser *colapp.Eraser
	source *colapp.Source
	api    *lateAPI
	guard  *grantGuard
}

// newColoniesParts builds the parts that need only the database and the clock. The eraser and the
// purger are always present: deletion works with the module switched off.
func newColoniesParts(db *pg.Pool, clk clock.Clock) *coloniesParts {
	store := colpg.New(db, id.Random{})
	api, guard := &lateAPI{}, &grantGuard{}
	return &coloniesParts{store: store, eraser: colapp.NewEraser(store), api: api, guard: guard,
		source: colapp.NewSource(api, store, guard, clk)}
}

// offer is the grant feature colonies adds when it is switched on.
func (*coloniesParts) offer() grantsdomain.Feature {
	return grantsdomain.Feature{Name: colapp.Feature, Scopes: []string{colapp.Scope}}
}

// syncPlan is the schedule a consent of the colonies feature writes with its grant: the source
// reads the character's colonies every sync interval. None while the module is off.
func (c *coloniesParts) syncPlan(enabled bool) grantspg.SyncPlan {
	if !enabled {
		return nil
	}
	return grantspg.SyncPlan{colapp.Feature: {{Source: c.source.Name(), Interval: c.source.Interval()}}}
}

// lateAPI is colonies' ESI reader, bound once the shared client exists.
type lateAPI struct{ api colapp.API }

func (l *lateAPI) CharacterColonies(ctx context.Context, ch id.Character, token secret.Secret) (colapp.Fetched, error) {
	if l.api == nil {
		return colapp.Fetched{}, fault.New(fault.Configuration, "colonies are not wired")
	}
	return l.api.CharacterColonies(ctx, ch, token)
}

// grantGuard answers whether a character still has an active grant with the colonies feature.
type grantGuard struct{ grants *grantsapp.Service }

func (g *grantGuard) Connected(ctx context.Context, ws id.Workspace, ch id.Character) (bool, error) {
	if g.grants == nil {
		return false, errors.New("grants are not wired")
	}
	views, err := g.grants.List(ctx, authority.Mint(ws))
	if err != nil {
		return false, err
	}
	for _, v := range views {
		if v.Character == ch && v.Status == grantsdomain.Active && slices.Contains(v.Features, colapp.Feature) {
			return true, nil
		}
	}
	return false, nil
}

// directory tells colonies which Discord user a workspace belongs to.
type directory struct{ acc *accapp.Service }

func (d directory) DiscordUser(ctx context.Context, ws id.Workspace) (*id.DiscordUser, error) {
	v, err := d.acc.WorkspaceView(ctx, authority.Mint(ws), ws)
	if err != nil {
		return nil, fault.Wrap(fault.TransientInfra, "the workspace could not be read", err)
	}
	return v.Discord, nil
}

// coloniesPolicy answers colonies' questions about a user's notifications from accounts.
type coloniesPolicy struct{ acc *accapp.Service }

func (p coloniesPolicy) Permission(ctx context.Context, user id.DiscordUser) (colapp.Permission, error) {
	v, err := p.acc.NotificationPermission(ctx, user)
	if err != nil {
		return 0, fault.Wrap(fault.TransientInfra, "the notification permission could not be read", err)
	}
	switch v {
	case accapp.NoConsent:
		return colapp.NoConsent, nil
	case accapp.Allowed:
		return colapp.Allowed, nil
	case accapp.Blocked:
		return colapp.Blocked, nil
	}
	return 0, fault.New(fault.PermanentInfra, "unknown notification permission")
}

func (p coloniesPolicy) Block(ctx context.Context, user id.DiscordUser, reason colapp.BlockReason, at clock.Millis) error {
	code := accdomain.CodeOther
	switch reason {
	case colapp.BlockedByUser:
		code = accdomain.CodeBlocked
	case colapp.AppUninstalled:
		code = accdomain.CodeAppUninstalled
	}
	if err := p.acc.BlockDelivery(ctx, user, code, at); err != nil {
		return fault.Wrap(fault.TransientInfra, "the delivery block could not be recorded", err)
	}
	return nil
}

// colonies is the wired module: what it mounts, runs and offers to Today.
type colonies struct {
	jobs   []jobs.Registration
	mounts []httpserver.Mount
	// today is colonies' source for the Today page; nil with the module off.
	today *colapp.Attention
	// service is the use cases; only tests reach it (export_test.go), because no route or command
	// proposes or confirms a pickup before the Discord gate.
	service *colapp.Service
	// ensure repairs the reminder schedule; run it at every start.
	ensure func(context.Context) error
}

// loadBook reads the versioned recipe data. No file means no recipes: every factory is then an
// unknown recipe and nothing is forecast for it. A file that does not parse stops start-up rather
// than forecast from a guess.
func loadBook(path string) (*coldomain.Book, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("colonies: the schematics file could not be read")
	}
	book, err := coldomain.ParseBook(raw)
	if err != nil {
		return nil, fmt.Errorf("colonies: %w", err)
	}
	return book, nil
}

// wireColonies completes the module once accounts, grants and the shared ESI client exist.
// With the module off it registers the tick handler (which does nothing) and mounts nothing.
func wireColonies(parts *coloniesParts, db *pg.Pool, cfg *config.Config, opts Options, ident *identity, clk clock.Clock, log *slog.Logger) (*colonies, error) {
	out := &colonies{ensure: func(context.Context) error { return nil }}
	// The tick handler is registered with the module off too, as a runner that does nothing: a tick
	// already queued is then accepted instead of failing as an unknown job type, and stopping
	// reminders never touches a confirmed pickup.
	enabled := cfg.Colonies.Enabled && cfg.Colonies.RemindersEnabled
	runner := colapp.NewReminderRunner(parts.store, clk, ident.sink, coloniesPolicy{ident.acc}, directory{ident.acc}, enabled)
	out.jobs = append(out.jobs, coljobs.Registration(runner, log))
	if !cfg.Colonies.Enabled {
		return out, nil
	}
	client, err := opts.esiClient(cfg, clk)
	if err != nil {
		return nil, err
	}
	book, err := loadBook(cfg.Colonies.SchematicsFile)
	if err != nil {
		return nil, err
	}
	parts.api.api = colesi.New(client)
	svc := colapp.NewService(parts.store, book, clk, id.Random{}, colapp.Options{Enabled: true, StaleAfter: cfg.Colonies.StaleAfter})
	out.service = svc
	out.today = colapp.NewAttention(svc, clk)
	if ident.auth != nil {
		out.mounts = append(out.mounts, colweb.New(ident.auth, svc).Mounts()...)
	}
	out.ensure = func(ctx context.Context) error {
		// Reminders off: no tick schedule is created, as in the reference. A row that exists is kept.
		if !cfg.Colonies.RemindersEnabled {
			return nil
		}
		if err := coljobs.EnsureSchedule(ctx, db, clk.Now()); err != nil {
			return fmt.Errorf("colonies: %w", err)
		}
		return nil
	}
	return out, nil
}
