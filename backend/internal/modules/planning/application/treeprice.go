package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// InstallJob is one manufacturing job whose install cost and time the pilot wants to know.
type InstallJob struct {
	Blueprint, Product id.Type
	Runs               uint64
	ME, TE             uint8
	// Profile names the facility profile to build in; empty means the workspace's only profile.
	Profile string
	// Character is whose skills set the job time (L04). The zero value names none: the quote then
	// has no Seconds, as in the build tree.
	Character id.Character
}

// InstallQuote is the install cost and time of a job. Cost is absent, with Reasons, when industry
// cannot say (no facility profile, no cost index): an absent cost is never zero.
type InstallQuote struct {
	Cost    money.Opt[money.Price]
	Seconds money.Opt[uint64]
	// Stale says the cost data behind Cost is older than industry's own limit: the cost is shown
	// but is not fresh, so it can never support a "cheaper" mark.
	Stale   bool
	Reasons []domain.Reason
}

// Installs is the industry read of a job's install cost and time under the pilot's facility
// profile. It may be absent: a build figure is then unknown with no_facility_profile.
type Installs interface {
	Install(ctx context.Context, a actor.Actor, j InstallJob) (InstallQuote, error)
}

// Volumes is the unit volume of a type in millionths of a cubic metre, for hauling. It may be
// absent: hauling is then not counted.
type Volumes interface {
	Volume(ctx context.Context, t id.Type) (micro uint64, known bool, err error)
}

// pricer prices one tree. Ladders are read once per (hub, type).
type pricer struct {
	t      *Trees
	ctx    context.Context
	a      actor.Actor
	set    HubSettings
	quotes map[[2]uint64]market.DepthQuote
	haul   map[id.Type]domain.Hauling
	// stock is what is free at the build location and not yet taken by a part priced earlier.
	stock map[id.Type]uint64
	built map[id.Type]domain.Figure
}

func (p *pricer) ladder(hub uint64, typ id.Type) (market.DepthQuote, error) {
	k := [2]uint64{hub, uint64(typ)}
	if q, ok := p.quotes[k]; ok {
		return q, nil
	}
	q, err := p.t.d.Hubs.Ladder(p.ctx, hub, typ)
	if err != nil {
		return market.DepthQuote{}, treeFailure(err)
	}
	p.quotes[k] = q
	return q, nil
}

func (p *pricer) hauling(typ id.Type) (domain.Hauling, error) {
	if h, ok := p.haul[typ]; ok {
		return h, nil
	}
	h := domain.Hauling{}
	if p.set.HaulingRate != nil && p.t.d.Volumes != nil {
		rate, err := money.NewPrice(*p.set.HaulingRate)
		if err == nil {
			h.Rate = money.Known(rate)
			micro, known, verr := p.t.d.Volumes.Volume(p.ctx, typ)
			if verr != nil {
				return h, treeFailure(verr)
			}
			h.UnitVolumeMicro, h.VolumeKnown = micro, known
		}
	}
	p.haul[typ] = h
	return h, nil
}

// offers prices units of a type at every hub, in the order of the settings.
func (p *pricer) offers(typ id.Type, units uint64) ([]domain.HubOffer, error) {
	h, err := p.hauling(typ)
	if err != nil {
		return nil, err
	}
	out := make([]domain.HubOffer, 0, len(p.set.Hubs))
	for _, hub := range p.set.Hubs {
		q, err := p.ladder(hub, typ)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.QuoteHub(hub, q, units, h))
	}
	return out, nil
}

// cheapest is the lowest complete figure; failing that the partial one with the fewest unpriced
// units; failing that an unknown figure carrying every reason. With no hub it is unknown (no_hub).
func cheapest(figs []domain.Figure) domain.Figure {
	var best *domain.Figure
	for i := range figs {
		f := &figs[i]
		if f.State() != domain.Complete {
			continue
		}
		if tf, _ := f.Total(); best == nil || tf.Hundredths() < mustTotal(best) {
			best = f
		}
	}
	if best != nil {
		return *best
	}
	for i := range figs {
		f := &figs[i]
		if f.State() == domain.Partial && (best == nil || f.Unpriced() < best.Unpriced()) {
			best = f
		}
	}
	if best != nil {
		return *best
	}
	var rs []domain.Reason
	for _, f := range figs {
		rs = append(rs, f.Reasons()...)
	}
	if len(figs) == 0 {
		rs = append(rs, domain.ReasonNoHub)
	}
	return domain.UnknownFigure(rs...)
}

func mustTotal(f *domain.Figure) int64 {
	t, _ := f.Total()
	return t.Hundredths()
}

// material is the cost of need units of an input of a built part: a part built by its own goal at
// its share of that goal's cost; otherwise units already free at the build location valued at what
// they would sell for at the valuation hub, and the rest bought at the cheapest hub.
func (p *pricer) material(in domain.Input, child *domain.Node) (domain.Figure, error) {
	if child != nil && child.Mode == domain.ModeBuild {
		if f, ok := p.built[child.Type]; ok {
			return f.Scale(in.Need, child.Quantity), nil
		}
	}
	own := in.Need
	if left := p.stock[in.Type]; left < own {
		own = left
	}
	p.stock[in.Type] -= own
	parts := make([]domain.Figure, 0, 2)
	if own > 0 {
		q, err := p.ladder(p.set.ValuationHub, in.Type)
		if err != nil {
			return domain.Figure{}, err
		}
		parts = append(parts, domain.ValueStock(own, q))
	}
	if rest := in.Need - own; rest > 0 {
		offers, err := p.offers(in.Type, rest)
		if err != nil {
			return domain.Figure{}, err
		}
		figs := make([]domain.Figure, len(offers))
		for i, o := range offers {
			figs[i] = o.Buy
		}
		parts = append(parts, cheapest(figs))
	}
	return domain.Sum(parts...), nil
}

func (p *pricer) install(n domain.Node) (domain.Figure, *uint64, error) {
	if p.t.d.Installs == nil || n.Recipe == nil || n.Recipe.Owned == nil {
		return domain.UnknownFigure(domain.ReasonNoFacilityProfile), nil, nil
	}
	q, err := p.t.d.Installs.Install(p.ctx, p.a, InstallJob{Blueprint: n.Recipe.Blueprint, Product: n.Type, Runs: n.Runs,
		ME: n.Recipe.Owned.ME, TE: n.Recipe.Owned.TE, Profile: p.set.FacilityProfile})
	if err != nil {
		return domain.Figure{}, nil, treeFailure(err)
	}
	var secs *uint64
	if s, ok := q.Seconds.Get(); ok {
		secs = &s
	}
	if c, ok := q.Cost.Get(); ok {
		if q.Stale {
			return domain.CompleteFigure(c, false, domain.ReasonPriceStale), secs, nil
		}
		return domain.CompleteFigure(c, true), secs, nil
	}
	rs := q.Reasons
	if len(rs) == 0 {
		rs = []domain.Reason{domain.ReasonNoFacilityProfile}
	}
	return domain.UnknownFigure(rs...), secs, nil
}

// price fills the figures of every node, deepest first so a built part is priced before its
// parents. A failed read of a ladder, a volume or an install quote fails the whole call.
func (t *Trees) price(ctx context.Context, a actor.Actor, tree domain.Tree, spec TreeSpec, free map[id.Type][]FreeGroup, views []NodeView) error {
	ws, err := workspaceOf(a)
	if err != nil {
		return err
	}
	set, err := t.settings(ctx, ws)
	if err != nil {
		return err
	}
	p := &pricer{t: t, ctx: ctx, a: a, set: set, quotes: map[[2]uint64]market.DepthQuote{}, haul: map[id.Type]domain.Hauling{},
		stock: map[id.Type]uint64{}, built: map[id.Type]domain.Figure{}}
	for typ, groups := range free {
		for _, g := range groups {
			if g.Key.Source == spec.Source && g.Key.LocationID == spec.LocationID {
				p.stock[typ] = sat(p.stock[typ], g.Free)
			}
		}
	}
	byType := map[id.Type]*domain.Node{}
	at := map[id.Type]int{}
	for i := range tree.Nodes {
		byType[tree.Nodes[i].Type] = &tree.Nodes[i]
		at[tree.Nodes[i].Type] = i
	}
	for i := len(tree.Nodes) - 1; i >= 0; i-- {
		n := tree.Nodes[i]
		v := &views[i]
		if v.Offers, err = p.offers(n.Type, n.Quantity); err != nil {
			return err
		}
		if n.Mode != domain.ModeBuild {
			// A part with a recipe that is left on buy has no build figure and no reason: an empty
			// reason is not one the wire form can carry.
			if n.Reason != "" {
				v.Build = domain.UnknownFigure(n.Reason)
			} else {
				v.Build = domain.UnknownFigure()
			}
			continue
		}
		mats := make([]domain.Figure, 0, len(n.Inputs))
		for _, in := range n.Inputs {
			f, err := p.material(in, byType[in.Type])
			if err != nil {
				return err
			}
			mats = append(mats, f)
		}
		install, secs, err := p.install(n)
		if err != nil {
			return err
		}
		v.Build, v.Seconds = domain.BuildCost(mats, install), secs
		p.built[n.Type] = v.Build
		v.Verdict = domain.Compare(v.Build, v.Offers)
	}
	return nil
}
