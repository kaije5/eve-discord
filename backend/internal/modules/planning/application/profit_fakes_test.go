package application_test

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

// The invented world of the profit finder tests: type ids and figures have the shape of real ones
// and are not SDE data or market prices.
const (
	jita   uint64 = 60003760
	amarr  uint64 = 60008494
	dodixi uint64 = 60011866

	regionJita  id.Region = 10000002
	regionAmarr id.Region = 10000043

	trit id.Type = 34
	pye  id.Type = 35
	iso  id.Type = 36

	homeLocation uint64 = 1_000_000_000_001
)

var (
	errBoom = errors.New("the neighbour is down")
	t0      = clock.Millis(1_800_000_000_000)
)

func wsOf(t testing.TB, s string) id.Workspace { return actors.Workspace(t, s) }

func char(t testing.TB, n int64) id.Character {
	t.Helper()
	c, err := id.CharacterFromDB(n)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func price(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

func amount(h int64) money.Amount {
	a, err := money.NewAmount(h)
	if err != nil {
		panic(err)
	}
	return a
}

func lv(p int64, v uint64) market.DepthLevel { return market.DepthLevel{Price: price(p), Volume: v} }

func freshQuote(asks, bids []market.DepthLevel) market.DepthQuote {
	at := t0
	return market.DepthQuote{State: market.Quoted, ObservedAt: &at, Freshness: market.Freshness{Kind: market.Fresh}, Asks: asks, Bids: bids}
}

func staleQuote(asks, bids []market.DepthLevel) market.DepthQuote {
	q := freshQuote(asks, bids)
	q.Freshness = market.Freshness{Kind: market.Stale, Age: 20 * time.Minute}
	return q
}

// ---- store

type fakeStore struct {
	mu        sync.Mutex
	settings  map[id.Workspace]application.ProfitSettings
	watch     map[id.Workspace][]application.ProfitWatchItem
	hidden    map[id.Workspace][]id.Type
	dismissed map[id.Workspace]map[id.Type]application.ProfitDismissal
	seen      map[id.Workspace]map[id.Type]application.ProfitSeen
	writes    int
	failRead  error
}

func newFakeStore() *fakeStore {
	return &fakeStore{settings: map[id.Workspace]application.ProfitSettings{}, watch: map[id.Workspace][]application.ProfitWatchItem{},
		hidden: map[id.Workspace][]id.Type{}, dismissed: map[id.Workspace]map[id.Type]application.ProfitDismissal{},
		seen: map[id.Workspace]map[id.Type]application.ProfitSeen{}}
}

func (s *fakeStore) ProfitSettings(_ context.Context, ws id.Workspace) (application.ProfitSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failRead != nil {
		return application.ProfitSettings{}, s.failRead
	}
	if v, ok := s.settings[ws]; ok {
		return v, nil
	}
	return application.DefaultProfitSettings(), nil
}

func (s *fakeStore) PutProfitSettings(_ context.Context, ws id.Workspace, set application.ProfitSettings, version uint64, _ clock.Millis) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.settings[ws].Version
	if cur != version {
		return 0, application.ErrConflict
	}
	set.Version = cur + 1
	s.settings[ws] = set
	s.writes++
	return set.Version, nil
}

func (s *fakeStore) ProfitWorkspaces(context.Context) ([]id.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []id.Workspace
	for ws, set := range s.settings {
		if len(set.Hubs) > 0 {
			out = append(out, ws)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

func (s *fakeStore) ProfitWatch(_ context.Context, ws id.Workspace) ([]application.ProfitWatchItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.watch[ws]), nil
}

func (s *fakeStore) PutProfitWatch(_ context.Context, ws id.Workspace, item application.ProfitWatchItem, now clock.Millis) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.watch[ws] {
		if w.Product == item.Product {
			item.AddedAt = w.AddedAt
			s.watch[ws][i] = item
			s.writes++
			return nil
		}
	}
	if len(s.watch[ws]) >= application.MaxProfitWatch {
		return application.ErrProfitLimit
	}
	item.AddedAt = now
	s.watch[ws] = append(s.watch[ws], item)
	s.writes++
	return nil
}

func (s *fakeStore) RemoveProfitWatch(_ context.Context, ws id.Workspace, p id.Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watch[ws] = slices.DeleteFunc(s.watch[ws], func(w application.ProfitWatchItem) bool { return w.Product == p })
	s.writes++
	return nil
}

func (s *fakeStore) ProfitHidden(_ context.Context, ws id.Workspace) ([]id.Type, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.hidden[ws])
	slices.Sort(out)
	return out, nil
}

func (s *fakeStore) HideBlueprint(_ context.Context, ws id.Workspace, b id.Type, _ clock.Millis) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.hidden[ws], b) {
		s.hidden[ws] = append(s.hidden[ws], b)
	}
	s.writes++
	return nil
}

func (s *fakeStore) UnhideBlueprint(_ context.Context, ws id.Workspace, b id.Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hidden[ws] = slices.DeleteFunc(s.hidden[ws], func(x id.Type) bool { return x == b })
	s.writes++
	return nil
}

func (s *fakeStore) ProfitDismissals(_ context.Context, ws id.Workspace) ([]application.ProfitDismissal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []application.ProfitDismissal
	for _, d := range s.dismissed[ws] {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Product < out[j].Product })
	return out, nil
}

func (s *fakeStore) DismissProfit(_ context.Context, ws id.Workspace, d application.ProfitDismissal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dismissed[ws] == nil {
		s.dismissed[ws] = map[id.Type]application.ProfitDismissal{}
	}
	s.dismissed[ws][d.Product] = d
	s.writes++
	return nil
}

func (s *fakeStore) RestoreProfit(_ context.Context, ws id.Workspace, p id.Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.dismissed[ws], p)
	s.writes++
	return nil
}

func (s *fakeStore) ProfitSeen(_ context.Context, ws id.Workspace, ps []id.Type) (map[id.Type]application.ProfitSeen, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[id.Type]application.ProfitSeen{}
	for _, p := range ps {
		if v, ok := s.seen[ws][p]; ok {
			out[p] = v
		}
	}
	return out, nil
}

func (s *fakeStore) RecordProfitSeen(_ context.Context, ws id.Workspace, v application.ProfitSeen) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[ws] == nil {
		s.seen[ws] = map[id.Type]application.ProfitSeen{}
	}
	s.seen[ws][v.Product] = v
	s.writes++
	return nil
}

// ---- neighbours

type fakeRecipes struct {
	cands   map[id.Workspace][]application.Candidate
	forProd map[id.Workspace]map[id.Type][]domain.Recipe
	err     error
	calls   int
}

func (f *fakeRecipes) Candidates(_ context.Context, ws id.Workspace, limit int) ([]application.Candidate, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	out := slices.Clone(f.cands[ws])
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeRecipes) ForProducts(_ context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[id.Type][]domain.Recipe{}
	for _, t := range types {
		if rs, ok := f.forProd[ws][t]; ok {
			out[t] = rs
			continue
		}
		// The real read gives the recipes of an owned product too.
		for _, c := range f.cands[ws] {
			if c.Product == t {
				out[t] = append(out[t], c.Recipe)
			}
		}
	}
	return out, nil
}

type fakeSelling struct {
	rates map[id.Character]application.FeeRates
	err   error
}

func (f *fakeSelling) Rates(_ context.Context, _ id.Workspace, ch id.Character) (application.FeeRates, error) {
	if f.err != nil {
		return application.FeeRates{}, f.err
	}
	if r, ok := f.rates[ch]; ok {
		return r, nil
	}
	return application.FeeRates{Reason: application.FeeNoSkills}, nil
}

type fakeInstalls struct {
	by   map[id.Type]application.InstallQuote
	jobs []application.InstallJob
	err  error
}

func (f *fakeInstalls) Install(_ context.Context, _ actor.Actor, j application.InstallJob) (application.InstallQuote, error) {
	f.jobs = append(f.jobs, j)
	if f.err != nil {
		return application.InstallQuote{}, f.err
	}
	if q, ok := f.by[j.Blueprint]; ok {
		return q, nil
	}
	return application.InstallQuote{Cost: money.Known(price(100_00)), Seconds: money.Known(uint64(3600))}, nil
}

// exactNeed is the material rule of the tests: base x runs less the ME share, rounded up, never
// below one unit per run.
type exactNeed struct{}

func (exactNeed) Need(base, runs uint64, me uint8) (uint64, error) {
	n := (base*runs*(100-uint64(me)) + 99) / 100
	return max(n, runs), nil
}

type fakeStock struct {
	free map[id.Type][]application.FreeGroup
	err  error
}

func (f *fakeStock) FreeByType(_ context.Context, _ actor.Actor, types []id.Type) (map[id.Type][]application.FreeGroup, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[id.Type][]application.FreeGroup{}
	for _, t := range types {
		if g, ok := f.free[t]; ok {
			out[t] = g
		}
	}
	return out, nil
}

type fakeVolumes struct{ micro map[id.Type]uint64 }

func (f fakeVolumes) Volume(_ context.Context, t id.Type) (uint64, bool, error) {
	v, ok := f.micro[t]
	return v, ok, nil
}

type fakeRealized struct {
	by  map[id.Type]application.RealizedSale
	err error
}

func (f fakeRealized) LastResolved(_ context.Context, _ id.Workspace, types []id.Type) (map[id.Type]application.RealizedSale, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[id.Type]application.RealizedSale{}
	for _, t := range types {
		if s, ok := f.by[t]; ok {
			out[t] = s
		}
	}
	return out, nil
}

type holdCall struct {
	Holder string
	Hubs   []uint64
	Types  []id.Type
}

type fakeMarkets struct {
	quotes    map[application.HubPair]market.DepthQuote
	baselines map[application.HubPair]application.HubBaseline
	regions   map[uint64]id.Region
	held      map[string]holdCall
	holds     []holdCall
	releases  []string
	ladderN   int
	ladderErr error
	holdErr   error
}

func newFakeMarkets() *fakeMarkets {
	return &fakeMarkets{quotes: map[application.HubPair]market.DepthQuote{}, baselines: map[application.HubPair]application.HubBaseline{},
		regions: map[uint64]id.Region{jita: regionJita, amarr: regionAmarr, dodixi: regionJita}, held: map[string]holdCall{}}
}

func (m *fakeMarkets) set(hub uint64, t id.Type, q market.DepthQuote) {
	m.quotes[application.HubPair{Station: hub, Type: t}] = q
}

func (m *fakeMarkets) Ladders(_ context.Context, pairs []application.HubPair) (map[application.HubPair]market.DepthQuote, error) {
	m.ladderN++
	if m.ladderErr != nil {
		return nil, m.ladderErr
	}
	out := make(map[application.HubPair]market.DepthQuote, len(pairs))
	for _, p := range pairs {
		if q, ok := m.quotes[p]; ok {
			out[p] = q
		} else {
			out[p] = market.NoPrices(market.NotCollected)
		}
	}
	return out, nil
}

func (m *fakeMarkets) Baselines(_ context.Context, pairs []application.HubPair, _ uint32) (map[application.HubPair]application.HubBaseline, error) {
	out := map[application.HubPair]application.HubBaseline{}
	for _, p := range pairs {
		out[p] = m.baselines[p]
	}
	return out, nil
}

func (m *fakeMarkets) Regions(_ context.Context, hubs []uint64) (map[uint64]id.Region, error) {
	out := map[uint64]id.Region{}
	for _, h := range hubs {
		if r, ok := m.regions[h]; ok {
			out[h] = r
		}
	}
	return out, nil
}

func (m *fakeMarkets) Hold(_ context.Context, holder string, hubs []uint64, types []id.Type) error {
	if m.holdErr != nil {
		return m.holdErr
	}
	c := holdCall{Holder: holder, Hubs: slices.Clone(hubs), Types: slices.Clone(types)}
	m.holds = append(m.holds, c)
	m.held[holder] = c
	return nil
}

func (m *fakeMarkets) Release(_ context.Context, holder string) error {
	m.releases = append(m.releases, holder)
	delete(m.held, holder)
	return nil
}

// ---- world

type world struct {
	t        testing.TB
	ws       id.Workspace
	a        actor.Actor
	store    *fakeStore
	recipes  *fakeRecipes
	selling  *fakeSelling
	installs *fakeInstalls
	stock    *fakeStock
	markets  *fakeMarkets
	realized fakeRealized
	clk      *clock.Manual
	profit   *application.Profit
	pilot    id.Character
}

func (w *world) deps() application.ProfitDeps {
	return application.ProfitDeps{Store: w.store, Recipes: w.recipes, Materials: exactNeed{}, Markets: w.markets, Selling: w.selling,
		Installs: w.installs, Stock: w.stock, Volumes: fakeVolumes{micro: map[id.Type]uint64{}}, Realized: w.realized, Clock: w.clk,
		Formula: "unchecked"}
}

func (w *world) rebuild(mod func(*application.ProfitDeps)) {
	w.t.Helper()
	d := w.deps()
	if mod != nil {
		mod(&d)
	}
	p, err := application.NewProfit(d)
	if err != nil {
		w.t.Fatal(err)
	}
	w.profit = p
}

func newWorld(t testing.TB) *world {
	t.Helper()
	ws := wsOf(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	w := &world{t: t, ws: ws, a: actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), store: newFakeStore(),
		recipes: &fakeRecipes{cands: map[id.Workspace][]application.Candidate{}, forProd: map[id.Workspace]map[id.Type][]domain.Recipe{}},
		selling: &fakeSelling{rates: map[id.Character]application.FeeRates{}}, installs: &fakeInstalls{by: map[id.Type]application.InstallQuote{}},
		stock: &fakeStock{free: map[id.Type][]application.FreeGroup{}}, markets: newFakeMarkets(), realized: fakeRealized{by: map[id.Type]application.RealizedSale{}},
		clk: clock.NewManual(t0), pilot: char(t, 90_000_001)}
	w.selling.rates[w.pilot] = application.FeeRates{Known: true, SalesTaxBP: 800, BrokerFeeBP: 300}
	w.rebuild(nil)
	return w
}

// settings saves the finder's settings: one hub (Jita) valuing stock, built at the pilot's home.
func (w *world) settings(mod func(*application.ProfitSettings)) {
	w.t.Helper()
	s := application.DefaultProfitSettings()
	s.Hubs, s.ValuationHub = []uint64{jita}, jita
	s.HasBuild, s.BuildSource, s.BuildLocation = true, inventory.CharacterSource(w.pilot), homeLocation
	if mod != nil {
		mod(&s)
	}
	w.store.settings[w.ws] = s
	w.store.settings[w.ws] = withVersion(s, 1)
}

func withVersion(s application.ProfitSettings, v uint64) application.ProfitSettings {
	s.Version = v
	return s
}

// owned adds a blueprint the pilot owns: an original (unlimited) at ME 10 and TE 20.
func (w *world) owned(product, blueprint id.Type, perRun uint64, mats ...domain.Material) *application.Candidate {
	w.t.Helper()
	c := application.Candidate{Character: w.pilot, ItemID: 5_000 + uint64(blueprint), Product: product, Unlimited: true,
		Recipe: domain.Recipe{Blueprint: blueprint, ProductPerRun: perRun, TimeSeconds: 3600, Materials: mats,
			Owned: &domain.OwnedBlueprint{ME: 10, TE: 20}}}
	w.recipes.cands[w.ws] = append(w.recipes.cands[w.ws], c)
	return &w.recipes.cands[w.ws][len(w.recipes.cands[w.ws])-1]
}

func mat(t id.Type, base uint64) domain.Material { return domain.Material{TypeID: t, Base: base} }

// atHome puts free stock at the build location.
func (w *world) atHome(t id.Type, units uint64) {
	w.stock.free[t] = append(w.stock.free[t], application.FreeGroup{
		Key: inventory.GroupKey{Source: inventory.CharacterSource(w.pilot), LocationID: homeLocation, TypeID: t}, Free: units})
}

// standardBook is the mineral market of the tests at Jita.
func (w *world) standardBook() {
	w.markets.set(jita, trit, freshQuote([]market.DepthLevel{lv(5_00, 40), lv(6_00, 1000)}, []market.DepthLevel{lv(4_00, 500)}))
	w.markets.set(jita, pye, freshQuote([]market.DepthLevel{lv(10_00, 1000)}, []market.DepthLevel{lv(8_00, 50)}))
}

func actorFor(t testing.TB, ws string) actor.Actor { return actors.For(t, ws) }
