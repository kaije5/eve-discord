package application

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ProfitView overrides the saved objective and price basis for one read. Empty means the settings'.
// A view saves nothing.
type ProfitView struct {
	Objective ProfitObjective
	Basis     PriceBasis
}

// ProfitMaterial is one input of a batch and where it comes from.
type ProfitMaterial struct {
	Type id.Type
	// Need is the units the batch needs at the blueprint's ME; FromStock of them are free stock at the
	// build location, valued at the best buy order of the valuation hub. The rest is bought.
	Need, FromStock uint64
	Stock, Buy      domain.Figure
	// Cost is Stock plus Buy; unknown, partial or complete.
	Cost domain.Figure
	// HasRecipe says the material can itself be built (D3 a: it is not expanded).
	HasRecipe bool
}

// ProfitHubSale is the batch sold at one hub on both bases, each with the profit it gives.
type ProfitHubSale struct {
	Hub                         uint64
	Instant, Listed             domain.Sale
	InstantProfit, ListedProfit domain.Signed
}

// ProfitRealized is the last resolved sale of the item, from finance, any origin.
type ProfitRealized struct {
	Units  uint64
	Gross  money.Price
	Profit money.Amount
	// MarginBP is profit x 10,000 / gross rounded down; HasMargin is false for a zero gross.
	MarginBP  int64
	HasMargin bool
	SoldAt    clock.Millis
}

// ProfitRow is one evaluated product, or one left out by a limit. Everything is exact: ISK is
// integer hundredths in the domain figures, and an unknown part is unknown, never zero.
type ProfitRow struct {
	Product   id.Type
	Group     domain.Group
	Reasons   []domain.Reason
	Quality   domain.Quality
	Formula   industry.FormulaStatus
	Label     string
	Watched   bool
	Owned     bool
	CanBuild  bool
	Blueprint id.Type
	Character id.Character
	// BorrowedFrom is the character whose skills gave the fee rates and job time of a row the pilot
	// does not own; zero for an owned row and when no character could be named.
	BorrowedFrom id.Character
	// BlueprintStale says the owner's blueprint list is older than its limit.
	BlueprintStale bool
	ME, TE         uint8
	Runs, Units    uint64
	// Absorbed is the units the market can take at the headline hub on the ranking basis.
	Absorbed uint64
	Hub      uint64

	Materials, Install, Invested domain.Figure
	Lines                        []ProfitMaterial
	// PartsWithRecipe counts materials that could be built instead (D3 a keeps them as bought).
	PartsWithRecipe int
	Seconds         money.Opt[uint64]

	// Sale is the headline hub on the ranking basis; Other the same hub on the other basis.
	Sale, Other domain.Sale
	// Profit is on the ranking basis, OtherProfit on the other. BeforeFees is the profit without
	// fees, shown labelled when only a fee rate is missing; it is never ranked.
	Profit, OtherProfit, BeforeFees domain.Signed
	Figures                         domain.Figures
	Hubs                            []ProfitHubSale

	Outlier bool
	// ObservedAt is the oldest price observation behind the row; 0 when there is none.
	ObservedAt clock.Millis
	Realized   *ProfitRealized
	// Key is the objective's figure of a ranked row.
	Key         int64
	Fingerprint string
	// Limit names the limit that left the row out (LimitProducts, LimitMarkets).
	Limit string
	// LastSeen is what the pilot last saw, in a single-row read.
	LastSeen *ProfitSeen

	drow domain.Row
}

// ProfitList is the evaluated list: ranked rows best first, every other row in its named group,
// and the rows the pilot dismissed.
type ProfitList struct {
	Settings ProfitSettings
	// Configured is false when no hub is set: nothing is evaluated.
	Configured bool
	Formula    industry.FormulaStatus
	Label      string
	Ranked     []ProfitRow
	Unranked   []ProfitRow
	Dismissed  []ProfitRow
	// Markets is the region-item markets the evaluated rows need, against MaxProfitMarkets.
	Markets int
}

// prefetched serves the ladders of one batch read to the shared quote book.
type prefetched map[HubPair]market.DepthQuote

var errLadderMissing = errors.New("planning: a requested ladder was not answered")

func (m prefetched) Ladder(_ context.Context, station uint64, t id.Type) (market.DepthQuote, error) {
	q, ok := m[HubPair{Station: station, Type: t}]
	if !ok {
		return market.DepthQuote{}, errLadderMissing
	}
	return q, nil
}

func viewSettings(set ProfitSettings, v ProfitView) (ProfitSettings, error) {
	if v.Objective != "" {
		if !v.Objective.Valid() {
			return set, invalid("Choose one of the listed objectives.")
		}
		set.Objective = v.Objective
	}
	if v.Basis != "" {
		if !v.Basis.Valid() {
			return set, invalid("Choose instant sale or a listed price.")
		}
		set.Basis = v.Basis
	}
	return set, nil
}

func policyOf(set ProfitSettings) domain.RankPolicy {
	pol := domain.RankPolicy{Objective: domain.Objective(set.Objective)}
	if set.MinMarginBP != nil && *set.MinMarginBP <= maxSettingsMargin {
		pol.MinMarginBP = money.Known(int64(*set.MinMarginBP))
	}
	if set.ExposureCap != nil {
		pol.ExposureCap = money.Known(*set.ExposureCap)
	}
	return pol
}

func saleBasis(b PriceBasis) domain.SaleBasis {
	if b == BasisListed {
		return domain.SaleListed
	}
	return domain.SaleInstant
}

// List evaluates every candidate and ranks it. It reads each neighbour once, writes nothing of the
// pilot's, and keeps no price: the same inputs give the same list.
func (p *Profit) List(ctx context.Context, a actor.Actor, view ProfitView) (ProfitList, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return ProfitList{}, err
	}
	saved, err := p.d.Store.ProfitSettings(ctx, ws)
	if err != nil {
		return ProfitList{}, err
	}
	set, err := viewSettings(saved, view)
	if err != nil {
		return ProfitList{}, err
	}
	out := ProfitList{Settings: saved, Configured: len(set.Hubs) > 0}
	out.Formula, out.Label = p.formulaOf()
	if !out.Configured {
		return out, nil
	}
	pl, err := p.plan(ctx, ws, set)
	if err != nil {
		return ProfitList{}, err
	}
	p.ensureHold(ctx, ws, set, pl)
	rows, err := p.evaluate(ctx, a, ws, set, pl.chosen, pl.owners)
	if err != nil {
		return ProfitList{}, err
	}
	out.Markets = pl.markets
	ranked, unranked, err := p.rank(set, rows)
	if err != nil {
		return ProfitList{}, err
	}
	over := make([]ProfitRow, 0, len(pl.over))
	for _, o := range pl.over {
		over = append(over, p.overRow(o, set.Basis))
	}
	sort.Slice(over, func(i, j int) bool { return over[i].Product < over[j].Product })
	dismissed, err := p.d.Store.ProfitDismissals(ctx, ws)
	if err != nil {
		return ProfitList{}, err
	}
	out.Ranked, out.Dismissed = splitDismissed(ranked, dismissed)
	var gone []ProfitRow
	out.Unranked, gone = splitDismissed(unranked, dismissed)
	out.Dismissed = append(out.Dismissed, gone...)
	out.Unranked = append(out.Unranked, over...)
	return out, nil
}

// dismissedRow says whether a stored dismissal still holds for the row as it is now.
func dismissedRow(r ProfitRow, d ProfitDismissal) bool {
	if r.Group == domain.GroupNotEvaluated {
		return false
	}
	figure, known := d.Figure.Get()
	return !domain.DismissalEnds(
		domain.Dismissal{Fingerprint: d.Fingerprint, Known: known, Figure: figure.Hundredths()},
		domain.Current{Fingerprint: r.Fingerprint, Ranked: r.Group == domain.GroupRanked, Figure: r.Key})
}

func splitDismissed(rows []ProfitRow, ds []ProfitDismissal) (kept, gone []ProfitRow) {
	by := make(map[id.Type]ProfitDismissal, len(ds))
	for _, d := range ds {
		by[d.Product] = d
	}
	for _, r := range rows {
		if d, ok := by[r.Product]; ok && dismissedRow(r, d) {
			gone = append(gone, r)
			continue
		}
		kept = append(kept, r)
	}
	return kept, gone
}

func (p *Profit) overRow(o overRow, basis PriceBasis) ProfitRow {
	f, label := p.formulaOf()
	// No price was read for the row, but it is a row on the wire: both of its sales name their basis
	// (the setting's first), as every evaluated row does.
	sale, other := domain.Sale{Basis: domain.SaleInstant}, domain.Sale{Basis: domain.SaleListed}
	if basis == BasisListed {
		sale, other = other, sale
	}
	return ProfitRow{Product: o.cand.product, Group: domain.GroupNotEvaluated, Reasons: []domain.Reason{domain.ReasonOverLimit}, Sale: sale, Other: other,
		Limit: o.limit, Quality: domain.QualityUnknown, Formula: f, Label: label, Watched: o.cand.watched, Owned: o.cand.owned,
		Blueprint: o.cand.recipe.Blueprint, Character: o.cand.character, Profit: domain.UnknownSigned(domain.ReasonOverLimit)}
}

// rank classifies the rows with the settings' policy and orders them: ranked first by the objective,
// the rest in their groups.
func (p *Profit) rank(set ProfitSettings, rows []ProfitRow) (ranked, unranked []ProfitRow, err error) {
	drows := make([]domain.Row, len(rows))
	by := make(map[id.Type]int, len(rows))
	for i, r := range rows {
		drows[i] = r.drow
		by[r.Product] = i
	}
	rk, err := domain.RankRows(drows, policyOf(set))
	if err != nil {
		return nil, nil, invalid("Choose one of the listed objectives.")
	}
	place := func(pl domain.Placement) ProfitRow {
		r := rows[by[pl.Product]]
		r.Group, r.Reasons, r.Key = pl.Group, pl.Reasons, pl.Key
		return r
	}
	for _, pl := range rk.Ranked {
		ranked = append(ranked, place(pl))
	}
	for _, pl := range rk.Unranked {
		unranked = append(unranked, place(pl))
	}
	return ranked, unranked, nil
}

// one evaluates a single product with the saved settings, for a detail read, a dismissal or a mark.
func (p *Profit) one(ctx context.Context, a actor.Actor, ws id.Workspace, product id.Type) (ProfitRow, error) {
	set, err := p.d.Store.ProfitSettings(ctx, ws)
	if err != nil {
		return ProfitRow{}, err
	}
	if len(set.Hubs) == 0 {
		return ProfitRow{}, invalid("Choose a hub first.")
	}
	pl, err := p.plan(ctx, ws, set)
	if err != nil {
		return ProfitRow{}, err
	}
	for _, o := range pl.over {
		if o.cand.product == product {
			return p.overRow(o, set.Basis), nil
		}
	}
	at := slices.IndexFunc(pl.chosen, func(c candidate) bool { return c.product == product })
	if at < 0 {
		return ProfitRow{}, ErrNotFound
	}
	rows, err := p.evaluate(ctx, a, ws, set, []candidate{pl.chosen[at]}, pl.owners)
	if err != nil {
		return ProfitRow{}, err
	}
	ranked, unranked, err := p.rank(set, rows)
	if err != nil {
		return ProfitRow{}, err
	}
	return append(ranked, unranked...)[0], nil
}

// Row is the detail of one product: every input, the hubs on both bases, the last realized sale and
// what the pilot last saw. It writes nothing.
func (p *Profit) Row(ctx context.Context, a actor.Actor, product id.Type) (ProfitRow, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return ProfitRow{}, err
	}
	row, err := p.one(ctx, a, ws, product)
	if err != nil {
		return ProfitRow{}, err
	}
	seen, err := p.d.Store.ProfitSeen(ctx, ws, []id.Type{product})
	if err != nil {
		return ProfitRow{}, err
	}
	if s, ok := seen[product]; ok {
		row.LastSeen = &s
	}
	return row, nil
}

// ---- evaluation

type evaluator struct {
	p     *Profit
	ctx   context.Context
	a     actor.Actor
	ws    id.Workspace
	set   ProfitSettings
	book  *quoteBook
	free  map[id.Type]uint64
	rates map[id.Character]FeeRates
	vol   map[id.Type]uint64
	volOK map[id.Type]bool
	base  map[HubPair]HubBaseline
	parts map[id.Type]bool
	// owners are the blueprint owners, ascending; borrow is the character a row the pilot does not
	// own takes its skills from, resolved once (borrowed says it was).
	owners   []id.Character
	borrow   id.Character
	borrowed bool
}

func (p *Profit) evaluate(ctx context.Context, a actor.Actor, ws id.Workspace, set ProfitSettings, chosen []candidate, owners []id.Character) ([]ProfitRow, error) {
	e := &evaluator{p: p, ctx: ctx, a: a, ws: ws, set: set, rates: map[id.Character]FeeRates{}, vol: map[id.Type]uint64{},
		volOK: map[id.Type]bool{}, free: map[id.Type]uint64{}, parts: map[id.Type]bool{}, owners: owners}
	var active []candidate
	typeSet := map[id.Type]struct{}{}
	matSet := map[id.Type]struct{}{}
	for _, c := range chosen {
		if c.blocked != "" {
			continue
		}
		active = append(active, c)
		for _, t := range candidateTypes(c) {
			typeSet[t] = struct{}{}
		}
		for _, m := range c.recipe.Materials {
			matSet[m.TypeID] = struct{}{}
		}
	}
	types := sortedTypes(typeSet)
	mats := sortedTypes(matSet)
	if len(active) > 0 {
		pairs := make([]HubPair, 0, len(types)*len(set.Hubs))
		for _, h := range set.Hubs {
			for _, t := range types {
				pairs = append(pairs, HubPair{Station: h, Type: t})
			}
		}
		quotes, err := p.d.Markets.Ladders(ctx, pairs)
		if err != nil {
			return nil, treeFailure(err)
		}
		e.book = newQuoteBook(ctx, prefetched(quotes), nil, HubSettings{Hubs: set.Hubs, ValuationHub: set.ValuationHub})
		if err := e.readStock(mats); err != nil {
			return nil, err
		}
		if err := e.readBaselines(active); err != nil {
			return nil, err
		}
		if p.d.Recipes != nil && len(mats) > 0 {
			got, err := p.d.Recipes.ForProducts(ctx, ws, mats)
			if err != nil {
				return nil, treeFailure(err)
			}
			for t, rs := range got {
				e.parts[t] = len(rs) > 0
			}
		}
	}
	rows := make([]ProfitRow, 0, len(chosen))
	for _, c := range chosen {
		r, err := e.row(c)
		if err != nil {
			return nil, err
		}
		rows = append(rows, r)
	}
	if err := e.readRealized(rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func sortedTypes(s map[id.Type]struct{}) []id.Type {
	out := make([]id.Type, 0, len(s))
	for t := range s {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// readStock reads the free units at the build location in one call. With no build location, or
// inventory switched off, no stock is used.
func (e *evaluator) readStock(mats []id.Type) error {
	if !e.set.HasBuild || e.p.d.Stock == nil || len(mats) == 0 {
		return nil
	}
	got, err := e.p.d.Stock.FreeByType(e.ctx, e.a, mats)
	if err != nil {
		return treeFailure(err)
	}
	for t, groups := range got {
		for _, g := range groups {
			if g.Key.Source == e.set.BuildSource && g.Key.LocationID == e.set.BuildLocation {
				e.free[t] = sat(e.free[t], g.Free)
			}
		}
	}
	return nil
}

func (e *evaluator) readBaselines(active []candidate) error {
	seen := map[HubPair]struct{}{}
	var pairs []HubPair
	for _, c := range active {
		for _, h := range e.set.Hubs {
			k := HubPair{Station: h, Type: c.product}
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				pairs = append(pairs, k)
			}
		}
	}
	got, err := e.p.d.Markets.Baselines(e.ctx, pairs, BaselineWindowDays)
	if err != nil {
		return treeFailure(err)
	}
	e.base = got
	return nil
}

func (e *evaluator) readRealized(rows []ProfitRow) error {
	if e.p.d.Realized == nil || len(rows) == 0 {
		return nil
	}
	types := make([]id.Type, 0, len(rows))
	for _, r := range rows {
		types = append(types, r.Product)
	}
	slices.Sort(types)
	if len(types) > MaxRealizedTypes {
		types = types[:MaxRealizedTypes]
	}
	got, err := e.p.d.Realized.LastResolved(e.ctx, e.ws, types)
	if err != nil {
		return treeFailure(err)
	}
	for i := range rows {
		s, ok := got[rows[i].Product]
		if !ok {
			continue
		}
		r := &ProfitRealized{Units: s.Units, Gross: s.Gross, Profit: s.Profit, SoldAt: s.SoldAt}
		r.MarginBP, r.HasMargin = domain.RealizedMarginBP(s.Gross, s.Profit)
		rows[i].Realized = r
	}
	return nil
}

// ratesOf reads one character's fee rates once per evaluation.
func (e *evaluator) ratesOf(ch id.Character) (FeeRates, error) {
	if e.p.d.Selling == nil || ch == (id.Character{}) {
		return FeeRates{Reason: FeeNoSkills}, nil
	}
	if r, ok := e.rates[ch]; ok {
		return r, nil
	}
	r, err := e.p.d.Selling.Rates(e.ctx, e.ws, ch)
	if err != nil {
		return FeeRates{}, treeFailure(err)
	}
	e.rates[ch] = r
	return r, nil
}

// skillsOf is the character whose skills price a candidate: the blueprint's owner, or for one the
// pilot does not own the borrowed character.
func (e *evaluator) skillsOf(c candidate) (id.Character, error) {
	if c.owned {
		return c.character, nil
	}
	return e.borrowedCharacter()
}

// borrowedCharacter resolves who lends skills to rows the pilot does not own (ADR 0047, amendment
// T11). A character the pilot chose is used as it is: without skills the row stays unknown and is
// never moved to another character. Otherwise the first of the build character and then the
// owners, lowest id first, whose rates are known and fresh; when none is, the first one tried, so
// its reason is the one shown, and with nobody to try the row has no character.
func (e *evaluator) borrowedCharacter() (id.Character, error) {
	if e.borrowed {
		return e.borrow, nil
	}
	e.borrowed = true
	if e.set.FeeCharacter != (id.Character{}) {
		e.borrow = e.set.FeeCharacter
		return e.borrow, nil
	}
	var order []id.Character
	if e.set.HasBuild {
		if ch, ok := e.set.BuildSource.Character(); ok && ch != (id.Character{}) {
			order = append(order, ch)
		}
	}
	for _, o := range e.owners {
		if !slices.Contains(order, o) {
			order = append(order, o)
		}
	}
	for _, ch := range order {
		r, err := e.ratesOf(ch)
		if err != nil {
			return id.Character{}, err
		}
		if r.Known && !r.Stale {
			e.borrow = ch
			return ch, nil
		}
	}
	if len(order) > 0 {
		e.borrow = order[0]
	}
	return e.borrow, nil
}

func (e *evaluator) feeRates(c candidate) (FeeRates, error) {
	ch, err := e.skillsOf(c)
	if err != nil {
		return FeeRates{}, err
	}
	return e.ratesOf(ch)
}

func (e *evaluator) unitVolume(t id.Type) (uint64, bool, error) {
	if e.p.d.Volumes == nil {
		return 0, false, nil
	}
	if ok, done := e.volOK[t]; done {
		return e.vol[t], ok, nil
	}
	micro, known, err := e.p.d.Volumes.Volume(e.ctx, t)
	if err != nil {
		return 0, false, treeFailure(err)
	}
	e.vol[t], e.volOK[t] = micro, known
	return micro, known, nil
}

func (e *evaluator) install(c candidate) (domain.Figure, money.Opt[uint64], error) {
	none := money.Unknown[uint64]()
	if e.p.d.Installs == nil {
		return domain.UnknownFigure(domain.ReasonNoFacilityProfile), none, nil
	}
	skills, err := e.skillsOf(c)
	if err != nil {
		return domain.Figure{}, none, err
	}
	q, err := e.p.d.Installs.Install(e.ctx, e.a, InstallJob{Blueprint: c.recipe.Blueprint, Product: c.product, Runs: c.runs,
		ME: c.recipe.Owned.ME, TE: c.recipe.Owned.TE, Profile: e.set.FacilityProfile, Character: skills})
	if err != nil {
		return domain.Figure{}, none, treeFailure(err)
	}
	if cost, ok := q.Cost.Get(); ok {
		if q.Stale {
			return domain.CompleteFigure(cost, false, domain.ReasonPriceStale), q.Seconds, nil
		}
		return domain.CompleteFigure(cost, true), q.Seconds, nil
	}
	rs := q.Reasons
	if len(rs) == 0 {
		rs = []domain.Reason{domain.ReasonNoFacilityProfile}
	}
	return domain.UnknownFigure(rs...), q.Seconds, nil
}

// observed keeps the oldest observation time of the quotes a row used.
type observed struct {
	at  clock.Millis
	set bool
}

func (o *observed) add(q market.DepthQuote) {
	if q.ObservedAt == nil {
		return
	}
	if !o.set || *q.ObservedAt < o.at {
		o.at, o.set = *q.ObservedAt, true
	}
}

func notCollected(q market.DepthQuote) bool { return q.State == market.NotCollected }

// materials prices the inputs of one batch. Each row is evaluated alone: free stock is not shared
// with the next row. Waiting is true when a part that has to be bought has no collected price yet.
func (e *evaluator) materials(c candidate, obs *observed) (lines []ProfitMaterial, total domain.Figure, waiting bool, err error) {
	left := map[id.Type]uint64{}
	for t, n := range e.free {
		left[t] = n
	}
	figs := make([]domain.Figure, 0, len(c.recipe.Materials))
	for _, m := range c.recipe.Materials {
		line := ProfitMaterial{Type: m.TypeID, HasRecipe: e.parts[m.TypeID]}
		need, nerr := e.p.d.Materials.Need(m.Base, c.runs, c.recipe.Owned.ME)
		switch {
		case errors.Is(nerr, domain.ErrTooLarge):
			line.Cost = domain.UnknownFigure(domain.ReasonTooLarge)
			lines, figs = append(lines, line), append(figs, line.Cost)
			continue
		case nerr != nil:
			return nil, domain.Figure{}, false, treeFailure(nerr)
		}
		line.Need = need
		own := min(need, left[m.TypeID])
		left[m.TypeID] -= own
		line.FromStock = own
		var parts []domain.Figure
		if own > 0 {
			q, err := e.book.ladder(e.set.ValuationHub, m.TypeID)
			if err != nil {
				return nil, domain.Figure{}, false, err
			}
			obs.add(q)
			waiting = waiting || notCollected(q)
			line.Stock = domain.ValueStock(own, q)
			parts = append(parts, line.Stock)
		}
		if rest := need - own; rest > 0 {
			offers, err := e.book.offers(m.TypeID, rest)
			if err != nil {
				return nil, domain.Figure{}, false, err
			}
			buys := make([]domain.Figure, len(offers))
			all := len(offers) > 0
			for i, o := range offers {
				buys[i] = o.Buy
				q, _ := e.book.ladder(o.Hub, m.TypeID)
				obs.add(q)
				all = all && notCollected(q)
			}
			waiting = waiting || all
			line.Buy = domain.Cheapest(buys)
			parts = append(parts, line.Buy)
		}
		line.Cost = domain.Sum(parts...)
		lines, figs = append(lines, line), append(figs, line.Cost)
	}
	return lines, domain.Sum(figs...), waiting, nil
}

// bestHub picks the headline hub: the highest complete and fresh profit, then complete but stale,
// then partial, then unknown; ties go to the lowest station id (design 4.3).
func bestHub(hubs []ProfitHubSale, listed bool) int {
	rank := func(s domain.Signed) int {
		switch {
		case s.State() == domain.Complete && s.Fresh():
			return 3
		case s.State() == domain.Complete:
			return 2
		case s.State() == domain.Partial:
			return 1
		}
		return 0
	}
	profit := func(h ProfitHubSale) domain.Signed {
		if listed {
			return h.ListedProfit
		}
		return h.InstantProfit
	}
	best := -1
	for i, h := range hubs {
		if best < 0 {
			best = i
			continue
		}
		a, b := profit(h), profit(hubs[best])
		ra, rb := rank(a), rank(b)
		switch {
		case ra != rb:
			if ra > rb {
				best = i
			}
		case ra >= 1:
			av, _ := a.Priced()
			bv, _ := b.Priced()
			if av.Hundredths() > bv.Hundredths() || (av.Hundredths() == bv.Hundredths() && h.Hub < hubs[best].Hub) {
				best = i
			}
		case h.Hub < hubs[best].Hub:
			best = i
		}
	}
	return best
}

func (e *evaluator) row(c candidate) (ProfitRow, error) {
	status, label := e.p.formulaOf()
	if !c.owned && c.blocked == "" {
		if _, err := e.borrowedCharacter(); err != nil {
			return ProfitRow{}, err
		}
	}
	r := ProfitRow{Product: c.product, Formula: status, Label: label, Watched: c.watched, Owned: c.owned, CanBuild: c.owned,
		Blueprint: c.recipe.Blueprint, Character: c.character, BlueprintStale: c.stale, ME: c.recipe.Owned.ME, TE: c.recipe.Owned.TE,
		Runs: c.runs, Units: c.units, Seconds: money.Unknown[uint64](), Fingerprint: e.fingerprint(c)}
	if c.blocked != "" {
		r.Profit = domain.UnknownSigned(c.blocked)
		r.Quality = domain.QualityOf(r.Profit)
		r.drow = domain.NewRow(c.product, false, r.Profit, money.Price{}, r.Seconds, money.Unknown[uint64]())
		return r, nil
	}
	var obs observed
	lines, mats, waiting, err := e.materials(c, &obs)
	if err != nil {
		return ProfitRow{}, err
	}
	r.Lines, r.Materials = lines, mats
	for _, l := range lines {
		if l.HasRecipe {
			r.PartsWithRecipe++
		}
	}
	install, secs, err := e.install(c)
	if err != nil {
		return ProfitRow{}, err
	}
	r.Install, r.Seconds = install, secs
	r.BorrowedFrom = e.borrowedFor(c)
	r.Invested = domain.BuildCost([]domain.Figure{mats}, install)

	rates, err := e.feeRates(c)
	if err != nil {
		return ProfitRow{}, err
	}
	in := domain.SaleInput{Units: c.units, RatesStale: rates.Known && rates.Stale}
	if rates.Known {
		in.SalesTaxBP, in.BrokerFeeBP = money.Known(uint64(rates.SalesTaxBP)), money.Known(uint64(rates.BrokerFeeBP))
	}
	collected := false
	for _, hub := range e.set.Hubs {
		q, err := e.book.ladder(hub, c.product)
		if err != nil {
			return ProfitRow{}, err
		}
		obs.add(q)
		collected = collected || !notCollected(q)
		in.Quote = q
		hs := ProfitHubSale{Hub: hub}
		in.Basis = domain.SaleInstant
		hs.Instant = domain.Sell(in)
		in.Basis = domain.SaleListed
		hs.Listed = domain.Sell(in)
		hs.InstantProfit = domain.Profit(hs.Instant.Net, r.Invested)
		hs.ListedProfit = domain.Profit(hs.Listed.Net, r.Invested)
		r.Hubs = append(r.Hubs, hs)
	}
	waiting = waiting || !collected
	listed := e.set.Basis == BasisListed
	best := bestHub(r.Hubs, listed)
	h := r.Hubs[best]
	r.Hub = h.Hub
	if listed {
		r.Sale, r.Other, r.Profit, r.OtherProfit = h.Listed, h.Instant, h.ListedProfit, h.InstantProfit
	} else {
		r.Sale, r.Other, r.Profit, r.OtherProfit = h.Instant, h.Listed, h.InstantProfit, h.ListedProfit
	}
	r.BeforeFees = domain.Profit(r.Sale.BeforeFees, r.Invested)
	r.Absorbed = c.units - min(c.units, r.Sale.Gross.Unpriced())
	if obs.set {
		r.ObservedAt = obs.at
	}
	r.Quality = domain.QualityOf(r.Profit)

	var volume = money.Unknown[uint64]()
	if micro, known, err := e.unitVolume(c.product); err != nil {
		return ProfitRow{}, err
	} else if known {
		if v, verr := domain.TotalVolumeMicro(c.units, micro); verr == nil {
			volume = money.Known(v)
		}
	}
	invested, _ := r.Invested.Total()
	r.drow = domain.NewRow(c.product, waiting, r.Profit, invested, r.Seconds, volume)
	r.Figures = r.drow.Figures

	// The outlier flag compares the average instant price with the regional baseline. It flags and
	// never gates.
	if b, ok := e.base[HubPair{Station: h.Hub, Type: c.product}]; ok && b.Known {
		if gross, ok := h.Instant.Gross.Priced(); ok {
			if sold := c.units - min(c.units, h.Instant.Gross.Unpriced()); sold > 0 {
				if avg, err := gross.MulDiv(1, sold, money.Floor); err == nil {
					r.Outlier = domain.IsOutlier(avg, b.Average)
				}
			}
		}
	}
	return r, nil
}

// borrowedFor is the character a row borrows skills from: none for an owned row, and for an unowned
// one the resolved character, or the chosen one when the row is not priced.
func (e *evaluator) borrowedFor(c candidate) id.Character {
	switch {
	case c.owned:
		return id.Character{}
	case e.borrowed:
		return e.borrow
	}
	return e.set.FeeCharacter
}

// fingerprint is the structure behind a row: the blueprint, the settings that change the result and
// the recipe itself. Prices are not in it.
func (e *evaluator) fingerprint(c candidate) string {
	in := domain.FingerprintInput{Blueprint: c.recipe.Blueprint, ME: c.recipe.Owned.ME, TE: c.recipe.Owned.TE,
		RunsLeft: c.runsLeft, HasRunsLeft: !c.unlimited, Owner: c.character.Get(), Owned: c.owned, Borrowed: e.borrowedFor(c).Get(),
		RecipeVersion: recipeVersion(c.recipe), FacilityProfile: e.set.FacilityProfile, Basis: saleBasis(e.set.Basis),
		BatchRuns: e.set.BatchRuns, Hubs: e.set.Hubs}
	if e.set.HasBuild {
		in.BuildLocation = fmt.Sprintf("%s@%d", e.set.BuildSource.String(), e.set.BuildLocation)
	}
	return domain.Fingerprint(in)
}

// recipeVersion stands for the imported recipe: its run size, time and materials.
func recipeVersion(r domain.Recipe) string {
	s := fmt.Sprintf("%d/%d/%d", r.Blueprint, r.ProductPerRun, r.TimeSeconds)
	for _, m := range r.Materials {
		s += fmt.Sprintf(",%d:%d", m.TypeID, m.Base)
	}
	return s
}
