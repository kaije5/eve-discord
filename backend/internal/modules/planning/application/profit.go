package application

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// The use cases of the L04 profit finder (ADR 0047). They compose the pure rules of
// planning/domain with the ports declared in profit*.go and tree*.go, and keep nothing that can go
// stale: the list is computed on every read. What they store is the pilot's own choices.

// Limits of the evaluation (design 4.10, decision D4 a).
const (
	// MaxProfitProducts is how many products one list evaluates.
	MaxProfitProducts = 100
	// MaxProfitMarkets is how many region-item markets the finder holds.
	MaxProfitMarkets = 600
	// maxCandidateRead bounds the owned blueprints one read asks industry for.
	maxCandidateRead = 2000
	// maxSettingsMargin bounds the minimum-margin filter, in basis points (10,000 %).
	maxSettingsMargin = 1_000_000
	// seenInterval is how often the same product's last-seen row can be replaced (one hour).
	seenInterval = 3_600_000
)

// The limit named by a row that was not evaluated.
const (
	LimitProducts = "products"
	LimitMarkets  = "markets"
)

// ProfitDeps are what the finder needs. NewProfit refuses a missing required one. Selling,
// Installs, Stock, Volumes, Realized, Profiles and Catalog may be nil (the neighbour is switched
// off): the rows that need it then carry the matching unknown reason, never a guessed figure.
type ProfitDeps struct {
	Store     ProfitStore
	Recipes   OwnedRecipes
	Materials Materials
	Markets   ProfitMarkets
	Selling   Selling
	Installs  Installs
	Stock     StockGroups
	Volumes   Volumes
	Realized  Realized
	Profiles  FacilityProfiles
	Catalog   HubCatalog
	// Formula is the configured formula version; industry.FormulaStatusOf decides the label.
	Formula string
	Clock   clock.Clock
}

// Profit is the profit finder's use cases.
type Profit struct {
	d ProfitDeps
	// held is the key of what this process last held per workspace, so an unchanged list does not
	// repeat a hold (a hold of 600 markets is a transaction of seconds). It is derived state: lost
	// on restart, and the first read after it holds again.
	mu   sync.Mutex
	held map[id.Workspace]string
}

// NewProfit builds the use cases.
func NewProfit(d ProfitDeps) (*Profit, error) {
	if d.Store == nil || d.Recipes == nil || d.Materials == nil || d.Markets == nil || d.Clock == nil {
		return nil, errors.New("planning: a required profit finder dependency is missing")
	}
	return &Profit{d: d, held: map[id.Workspace]string{}}, nil
}

func invalid(text string) error { return Invalid(text) }

// ---- settings

// Settings reads the settings of the actor's workspace, or the defaults at version 0.
func (p *Profit) Settings(ctx context.Context, a actor.Actor) (ProfitSettings, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return ProfitSettings{}, err
	}
	return p.d.Store.ProfitSettings(ctx, ws)
}

// FacilityProfileNames lists the workspace's facility profiles the settings can name.
func (p *Profit) FacilityProfileNames(ctx context.Context, a actor.Actor) ([]string, error) {
	if _, err := workspaceOf(a); err != nil {
		return nil, err
	}
	if p.d.Profiles == nil {
		return nil, nil
	}
	names, err := p.d.Profiles.Names(ctx, a)
	if err != nil {
		return nil, treeFailure(err)
	}
	return names, nil
}

func (p *Profit) validate(ctx context.Context, a actor.Actor, s ProfitSettings) error {
	switch {
	case !s.Objective.Valid():
		return invalid("Choose one of the listed objectives.")
	case !s.Basis.Valid():
		return invalid("Choose instant sale or a listed price.")
	case s.BatchRuns < MinBatchRuns || s.BatchRuns > MaxBatchRuns:
		return invalid("A batch is 1 to 1,000 runs.")
	case len(s.Hubs) > MaxProfitHubs:
		return invalid("Choose at most three hubs.")
	case len(s.Hubs) == 0 && s.ValuationHub != 0:
		return invalid("Name a hub before choosing which one values your stock.")
	case len(s.Hubs) > 0 && !slices.Contains(s.Hubs, s.ValuationHub):
		return invalid("The hub that values your stock must be one of your hubs.")
	case s.MinMarginBP != nil && *s.MinMarginBP > maxSettingsMargin:
		return invalid("That minimum margin is out of range.")
	case s.ExposureCap != nil && s.ExposureCap.Hundredths() <= 0:
		return invalid("The cap on ISK invested must be more than zero.")
	}
	for i, h := range s.Hubs {
		if slices.Contains(s.Hubs[:i], h) {
			return invalid("Each hub can be listed once.")
		}
		if p.d.Catalog != nil {
			known, err := p.d.Catalog.HasStation(ctx, h)
			if err != nil {
				return treeFailure(err)
			}
			if !known {
				return invalid("One of the hubs is not a known trade station.")
			}
		}
	}
	if s.FacilityProfile != "" {
		names, err := p.FacilityProfileNames(ctx, a)
		if err != nil {
			return err
		}
		if !slices.Contains(names, s.FacilityProfile) {
			return invalid("That facility profile does not exist.")
		}
	}
	return nil
}

// SaveSettings replaces the settings if the stored version is the one given (0 when none is stored)
// and returns the new version. The finder's market holds follow the change.
func (p *Profit) SaveSettings(ctx context.Context, a actor.Actor, s ProfitSettings, version uint64) (uint64, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return 0, err
	}
	if err := p.validate(ctx, a, s); err != nil {
		return 0, err
	}
	v, err := p.d.Store.PutProfitSettings(ctx, ws, s, version, p.d.Clock.Now())
	if err != nil {
		return 0, err
	}
	p.changed(ctx, a)
	return v, nil
}

// ---- the pilot's own lists

// ProfitLists are the pilot's own lists: the watchlist in the order items were added and the hidden
// blueprint types in ascending order. A hidden blueprint is in no row, so the page learns of it here.
type ProfitLists struct {
	Watch  []ProfitWatchItem
	Hidden []id.Type
}

// Lists reads the pilot's watchlist and hidden blueprints. It writes nothing.
func (p *Profit) Lists(ctx context.Context, a actor.Actor) (ProfitLists, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return ProfitLists{}, err
	}
	watch, err := p.d.Store.ProfitWatch(ctx, ws)
	if err != nil {
		return ProfitLists{}, err
	}
	hidden, err := p.d.Store.ProfitHidden(ctx, ws)
	if err != nil {
		return ProfitLists{}, err
	}
	return ProfitLists{Watch: watch, Hidden: hidden}, nil
}

// Watch adds a product to the watchlist with its assumed ME and TE, or changes them. The product
// must have a manufacturing recipe in the imported data; a blueprint the pilot does not own is priced
// with the assumed efficiencies and can never open a goal (D1).
func (p *Profit) Watch(ctx context.Context, a actor.Actor, item ProfitWatchItem) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	if item.AssumedME > MaxAssumedME || item.AssumedTE > MaxAssumedTE {
		return invalid("The assumed ME is 0 to 10 and the assumed TE 0 to 20.")
	}
	got, err := p.d.Recipes.ForProducts(ctx, ws, []id.Type{item.Product})
	if err != nil {
		return treeFailure(err)
	}
	if len(got[item.Product]) == 0 {
		return invalid("That item has no manufacturing recipe in the imported data.")
	}
	if err := p.d.Store.PutProfitWatch(ctx, ws, item, p.d.Clock.Now()); err != nil {
		return err
	}
	p.changed(ctx, a)
	return nil
}

// Unwatch removes a watchlist item; one that is not listed is not an error.
func (p *Profit) Unwatch(ctx context.Context, a actor.Actor, product id.Type) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	if err := p.d.Store.RemoveProfitWatch(ctx, ws, product); err != nil {
		return err
	}
	p.changed(ctx, a)
	return nil
}

// Hide removes a blueprint the pilot never builds from the list, which also frees market budget.
func (p *Profit) Hide(ctx context.Context, a actor.Actor, blueprint id.Type) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	if err := p.d.Store.HideBlueprint(ctx, ws, blueprint, p.d.Clock.Now()); err != nil {
		return err
	}
	p.changed(ctx, a)
	return nil
}

// Unhide puts a hidden blueprint back.
func (p *Profit) Unhide(ctx context.Context, a actor.Actor, blueprint id.Type) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	if err := p.d.Store.UnhideBlueprint(ctx, ws, blueprint); err != nil {
		return err
	}
	p.changed(ctx, a)
	return nil
}

// Dismiss hides a product until its evidence changes (design 4.8): it stores the structure behind
// the row and, when the row is ranked now, the objective's figure.
func (p *Profit) Dismiss(ctx context.Context, a actor.Actor, product id.Type) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	row, err := p.one(ctx, a, ws, product)
	if err != nil {
		return err
	}
	if row.Group == domain.GroupNotEvaluated {
		return invalid("That row was not evaluated, so there is nothing to dismiss.")
	}
	d := ProfitDismissal{Product: product, Fingerprint: row.Fingerprint, Figure: money.Unknown[money.Amount](), DismissedAt: p.d.Clock.Now()}
	if row.Group == domain.GroupRanked {
		if v, err := money.NewAmount(row.Key); err == nil {
			d.Figure = money.Known(v)
		}
	}
	return p.d.Store.DismissProfit(ctx, ws, d)
}

// Restore brings a dismissed row back at once.
func (p *Profit) Restore(ctx context.Context, a actor.Actor, product id.Type) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	return p.d.Store.RestoreProfit(ctx, ws, product)
}

// MarkSeen records what the pilot saw for a product, at most once an hour: a call inside the hour
// writes nothing and says so. Only this explicit call writes; a read never does.
func (p *Profit) MarkSeen(ctx context.Context, a actor.Actor, product id.Type) (bool, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return false, err
	}
	now := p.d.Clock.Now()
	last, err := p.d.Store.ProfitSeen(ctx, ws, []id.Type{product})
	if err != nil {
		return false, err
	}
	if s, ok := last[product]; ok && now-s.SeenAt < seenInterval {
		return false, nil
	}
	row, err := p.one(ctx, a, ws, product)
	if err != nil {
		return false, err
	}
	if row.Group == domain.GroupNotEvaluated {
		return false, invalid("That row was not evaluated, so there is nothing to record.")
	}
	s := ProfitSeen{Product: product, Invested: optTotal(row.Invested), Gross: optTotal(row.Sale.Gross), Fees: optTotal(row.Sale.Fees),
		ObservedAt: row.ObservedAt, SeenAt: now, Profit: money.Unknown[money.Amount](), ProfitPerHour: money.Unknown[money.Amount]()}
	if v, ok := row.Profit.Amount(); ok {
		s.Profit = money.Known(v)
	}
	if v, ok := row.Figures.PerHour.Value(); ok {
		if amt, err := money.NewAmount(v); err == nil {
			s.ProfitPerHour = money.Known(amt)
		}
	}
	if err := p.d.Store.RecordProfitSeen(ctx, ws, s); err != nil {
		return false, err
	}
	return true, nil
}

func optTotal(f domain.Figure) money.Opt[money.Amount] {
	if v, ok := f.Total(); ok {
		return money.Known(v.AsAmount())
	}
	return money.Unknown[money.Amount]()
}

// ---- market holds

func profitHolder(ws id.Workspace) string { return "planning:profit:" + ws.String() }

// HoldMarkets makes the market holds of the workspace exactly the markets the list needs now,
// whole and repeatable: it releases the holder when nothing is evaluated or no hub is set. It is
// called when the settings, the watchlist or the hidden list change, and by RestoreHolds.
func (p *Profit) HoldMarkets(ctx context.Context, a actor.Actor) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	return p.holdWorkspace(ctx, ws)
}

func (p *Profit) holdWorkspace(ctx context.Context, ws id.Workspace) error {
	set, err := p.d.Store.ProfitSettings(ctx, ws)
	if err != nil {
		return err
	}
	pl, err := p.plan(ctx, ws, set)
	if err != nil {
		return err
	}
	return p.applyHold(ctx, ws, set, pl)
}

func (p *Profit) applyHold(ctx context.Context, ws id.Workspace, set ProfitSettings, pl profitPlan) error {
	key := holdKey(set.Hubs, pl.types)
	holder := profitHolder(ws)
	var err error
	if len(set.Hubs) == 0 || len(pl.types) == 0 {
		err = p.d.Markets.Release(ctx, holder)
	} else {
		err = p.d.Markets.Hold(ctx, holder, set.Hubs, pl.types)
	}
	if err != nil {
		p.setHeld(ws, "", false)
		return treeFailure(err)
	}
	p.setHeld(ws, key, true)
	return nil
}

func (p *Profit) setHeld(ws id.Workspace, key string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ok {
		p.held[ws] = key
	} else {
		delete(p.held, ws)
	}
}

// ensureHold holds what the list needs unless this process already holds exactly that. A failure is
// logged: the list still answers from what was collected.
func (p *Profit) ensureHold(ctx context.Context, ws id.Workspace, set ProfitSettings, pl profitPlan) {
	key := holdKey(set.Hubs, pl.types)
	p.mu.Lock()
	cur, ok := p.held[ws]
	p.mu.Unlock()
	if ok && cur == key {
		return
	}
	if err := p.applyHold(ctx, ws, set, pl); err != nil && !fault.IsCancellation(err) {
		slog.Warn("planning could not register the market demand of the profit finder", "error", err)
	}
}

// changed follows a change of the pilot's choices: the holder is replaced whole. The change is
// already stored, so a failure is logged, not returned.
func (p *Profit) changed(ctx context.Context, a actor.Actor) {
	p.setHeld(a.Workspace(), "", false)
	if err := p.HoldMarkets(ctx, a); err != nil && !fault.IsCancellation(err) {
		slog.Warn("planning could not register the market demand of the profit finder", "error", err)
	}
}

// RestoreHolds is the repair at start: it holds again the markets of every workspace that saved a
// hub list, after market data's own reconcile. It is idempotent. It carries on past a workspace it
// cannot restore and returns how many it did restore with the failures joined.
func (p *Profit) RestoreHolds(ctx context.Context) (int, error) {
	list, err := p.d.Store.ProfitWorkspaces(ctx)
	if err != nil {
		return 0, err
	}
	var failed []error
	n := 0
	for _, ws := range list {
		if err := p.holdWorkspace(ctx, ws); err != nil {
			if fault.IsCancellation(err) {
				return n, err
			}
			failed = append(failed, err)
			continue
		}
		n++
	}
	return n, errors.Join(failed...)
}

func holdKey(hubs []uint64, types []id.Type) string {
	b := make([]byte, 0, 8*len(hubs)+4*len(types)+2)
	for _, h := range hubs {
		b = append(b, byte(h>>56), byte(h>>48), byte(h>>40), byte(h>>32), byte(h>>24), byte(h>>16), byte(h>>8), byte(h))
	}
	b = append(b, '|')
	for _, t := range types {
		b = append(b, byte(t>>24), byte(t>>16), byte(t>>8), byte(t))
	}
	return string(b)
}

// formulaOf is the formula status and the label every row carries while it is unchecked.
func (p *Profit) formulaOf() (industry.FormulaStatus, string) {
	s := industry.FormulaStatusOf(p.d.Formula)
	return s, s.Label()
}
