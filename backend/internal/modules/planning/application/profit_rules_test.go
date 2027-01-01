package application_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ---- the limits of design 4.10 and the order of 4.1

// manyProducts owns n blueprints whose products each need the same mineral, so the only markets
// are the products and one mineral.
func manyProducts(t testing.TB, n int) *world {
	w := newWorld(t)
	w.settings(nil)
	w.markets.set(jita, trit, freshQuote([]market.DepthLevel{lv(5_00, 100_000)}, nil))
	for i := 0; i < n; i++ {
		p, bp := id.Type(10_000+i), id.Type(20_000+i)
		w.owned(p, bp, 1, mat(trit, 10))
		w.markets.set(jita, p, freshQuote(nil, []market.DepthLevel{lv(1_000_00, 1000)}))
	}
	return w
}

func TestAtMostAHundredProductsAreEvaluatedAndTheRestNameTheLimit(t *testing.T) {
	w := manyProducts(t, 101)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	var ranked, notEvaluated int
	for _, r := range slices.Concat(l.Ranked, l.Unranked) {
		switch r.Group {
		case domain.GroupRanked:
			ranked++
		case domain.GroupNotEvaluated:
			notEvaluated++
			if r.Limit != application.LimitProducts || !hasReason(r.Reasons, domain.ReasonOverLimit) || r.Product != 10_100 {
				t.Errorf("the product after the hundredth: %+v", r)
			}
		}
	}
	if ranked != application.MaxProfitProducts || notEvaluated != 1 {
		t.Fatalf("ranked %d, not evaluated %d", ranked, notEvaluated)
	}
	// The hold is the products and the mineral, each once.
	if h := w.markets.held["planning:profit:"+w.ws.String()]; len(h.Types) != 101 {
		t.Fatalf("held %d types", len(h.Types))
	}
}

func TestTheMarketCapStopsTheListAtTheFirstProductThatDoesNotFit(t *testing.T) {
	w := newWorld(t)
	w.settings(nil)
	// 60 products of 12 private materials each: 13 markets apiece at one hub, so 46 fit into 600.
	for i := 0; i < 60; i++ {
		var ms []domain.Material
		for j := 0; j < 12; j++ {
			mt := id.Type(100_000 + i*12 + j)
			ms = append(ms, mat(mt, 1))
			w.markets.set(jita, mt, freshQuote([]market.DepthLevel{lv(1_00, 1_000_000)}, nil))
		}
		p := id.Type(10_000 + i)
		w.owned(p, id.Type(20_000+i), 1, ms...)
		w.markets.set(jita, p, freshQuote(nil, []market.DepthLevel{lv(1_000_00, 1000)}))
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	evaluated, over := 0, 0
	for _, r := range slices.Concat(l.Ranked, l.Unranked) {
		if r.Group == domain.GroupNotEvaluated {
			over++
			if r.Limit != application.LimitMarkets {
				t.Errorf("limit %q", r.Limit)
			}
		} else {
			evaluated++
		}
	}
	if evaluated != 46 || over != 14 || l.Markets != 46*13 || l.Markets > application.MaxProfitMarkets {
		t.Fatalf("evaluated %d over %d markets %d", evaluated, over, l.Markets)
	}
	if h := w.markets.held["planning:profit:"+w.ws.String()]; len(h.Types) != 46*13 {
		t.Fatalf("held %d markets", len(h.Types))
	}
}

// Two hubs of one region are one set of markets; a second region doubles it.
func TestHubsOfOneRegionCountOnceAgainstTheMarketCap(t *testing.T) {
	w := manyProducts(t, 3)
	w.settings(func(s *application.ProfitSettings) { s.Hubs = []uint64{jita, dodixi}; s.ValuationHub = jita })
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil || l.Markets != 4 {
		t.Fatalf("one region: markets %d err %v", l.Markets, err)
	}
	w.settings(func(s *application.ProfitSettings) { s.Hubs = []uint64{jita, amarr}; s.ValuationHub = jita })
	l, err = w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil || l.Markets != 8 {
		t.Fatalf("two regions: markets %d err %v", l.Markets, err)
	}
}

// ---- watchlist, D1

func (w *world) watchable(product, blueprint id.Type, mats ...domain.Material) {
	if w.recipes.forProd[w.ws] == nil {
		w.recipes.forProd[w.ws] = map[id.Type][]domain.Recipe{}
	}
	w.recipes.forProd[w.ws][product] = []domain.Recipe{{Blueprint: blueprint, ProductPerRun: 1, TimeSeconds: 3600, Materials: mats}}
}

func TestAWatchedItemIsPricedWithAnAssumedBlueprintAndNeverOpensAGoal(t *testing.T) {
	w := whatPaysBest(t)
	w.watchable(1008, 2008, mat(trit, 10))
	w.markets.set(jita, 1008, freshQuote(nil, []market.DepthLevel{lv(800_00, 100)}))
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 1008, AssumedME: 10, AssumedTE: 20}); err != nil {
		t.Fatal(err)
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1008)
	if r.Owned || r.CanBuild || !r.Watched || r.Character != (id.Character{}) {
		t.Fatalf("a watched unowned item: owned %v can build %v watched %v", r.Owned, r.CanBuild, r.Watched)
	}
	// No owner, no skills: fees and time are unknown, so the row is never ranked; what it shows is
	// the profit before fees.
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoFeeRate) {
		t.Fatalf("group %v reasons %v", r.Group, r.Reasons)
	}
	if _, ok := r.BeforeFees.Amount(); !ok {
		t.Fatal("profit before fees is shown")
	}
	// The assumed ME sets the need: 10 runs x 10 x 90 % = 90 trit (no stock of its own: 30 free).
	j := installJobFor(w, 2008)
	if j == nil || j.ME != 10 || j.TE != 20 || j.Character != (id.Character{}) {
		t.Fatalf("install job %+v", j)
	}
}

func TestAWatchedItemComesFirstInTheOrderAndAnOwnedOneKeepsItsBlueprint(t *testing.T) {
	w := manyProducts(t, 101)
	w.watchable(10_100, 20_100, mat(trit, 10))
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 10_100}); err != nil {
		t.Fatal(err)
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	// The watched product is also owned: the owned blueprint wins, so it is buildable.
	r := rowOf(t, l, 10_100)
	if r.Group == domain.GroupNotEvaluated || !r.Owned || !r.CanBuild || !r.Watched {
		t.Fatalf("the watched owned product: %+v", r)
	}
	// It took the first place, so the last owned one is the one left out.
	if r := rowOf(t, l, 10_099); r.Group != domain.GroupNotEvaluated {
		t.Fatalf("the last product by blueprint id is not evaluated: %v", r.Group)
	}
}

// A row that was not evaluated is still a row on the wire: its two sales name their bases (the
// setting's first, the other second), so the contract's enum holds for every row (found by L04 T10).
func TestARowOverALimitNamesBothSaleBasesWhateverTheSettingIs(t *testing.T) {
	for _, basis := range []application.PriceBasis{application.BasisInstant, application.BasisListed} {
		w := manyProducts(t, 101)
		s, _ := w.profit.Settings(bg, w.a)
		s.Basis = basis
		if _, err := w.profit.SaveSettings(bg, w.a, s, s.Version); err != nil {
			t.Fatal(err)
		}
		l, err := w.profit.List(bg, w.a, application.ProfitView{})
		if err != nil {
			t.Fatal(err)
		}
		r := rowOf(t, l, 10_100)
		other := domain.SaleListed
		main := domain.SaleInstant
		if basis == application.BasisListed {
			main, other = domain.SaleListed, domain.SaleInstant
		}
		if r.Group != domain.GroupNotEvaluated || r.Sale.Basis != main || r.Other.Basis != other {
			t.Fatalf("basis %v: %v sale %q other %q", basis, r.Group, r.Sale.Basis, r.Other.Basis)
		}
		one, err := w.profit.Row(bg, w.a, 10_100)
		if err != nil || one.Sale.Basis != main || one.Other.Basis != other {
			t.Fatalf("the detail of the same row: %+v %v", one.Sale.Basis, err)
		}
	}
}

func TestAWatchedItemWithNoManufacturingRecipeIsRefused(t *testing.T) {
	w := whatPaysBest(t)
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 9_999}); !isInvalid(err) {
		t.Fatalf("no recipe: %v", err)
	}
	w.watchable(1008, 2008, mat(trit, 10))
	for _, item := range []application.ProfitWatchItem{{Product: 1008, AssumedME: 11}, {Product: 1008, AssumedTE: 21}} {
		if err := w.profit.Watch(bg, w.a, item); !isInvalid(err) {
			t.Fatalf("out of range %+v: %v", item, err)
		}
	}
}

func TestAHiddenBlueprintLeavesTheListAndFreesItsMarkets(t *testing.T) {
	w := whatPaysBest(t)
	if err := w.profit.Hide(bg, w.a, 2002); err != nil {
		t.Fatal(err)
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range slices.Concat(l.Ranked, l.Unranked) {
		if r.Product == 1002 {
			t.Fatal("a hidden blueprint is evaluated")
		}
	}
	if h := w.markets.held["planning:profit:"+w.ws.String()]; slices.Contains(h.Types, id.Type(1002)) {
		t.Fatalf("the hidden product is still held: %v", h.Types)
	}
	if err := w.profit.Unhide(bg, w.a, 2002); err != nil {
		t.Fatal(err)
	}
	if l, _ = w.profit.List(bg, w.a, application.ProfitView{}); len(l.Ranked) != 2 {
		t.Fatalf("unhidden: %d ranked", len(l.Ranked))
	}
}

// A copy with no runs left once plans are counted cannot build: unknown, named, never zero.
func TestACopyWithItsRunsCommittedHasNoBatch(t *testing.T) {
	w := whatPaysBest(t)
	c := &w.recipes.cands[w.ws][0]
	c.Unlimited, c.RunsLeft, c.CommittedRuns = false, 10, 10
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1001)
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoBlueprintRuns) {
		t.Fatalf("no runs: %v %v", r.Group, r.Reasons)
	}
	// A copy with fewer runs than the batch builds a shorter batch.
	c.CommittedRuns, c.RunsLeft = 0, 4
	l, _ = w.profit.List(bg, w.a, application.ProfitView{})
	if r := rowOf(t, l, 1001); r.Runs != 4 || r.Units != 8 {
		t.Fatalf("limited by the copy: %d runs %d units", r.Runs, r.Units)
	}
}

func TestTheBestOwnedBlueprintOfAProductIsUsedAndNamed(t *testing.T) {
	w := whatPaysBest(t)
	other := char(t, 90_000_002)
	w.selling.rates[other] = application.FeeRates{Known: true, SalesTaxBP: 500, BrokerFeeBP: 300}
	better := w.recipes.cands[w.ws][0]
	better.Character, better.ItemID = other, 9_999
	better.Recipe.Owned = &domain.OwnedBlueprint{ME: 10, TE: 20}
	worse := w.recipes.cands[w.ws][0]
	worse.Character, worse.ItemID = w.pilot, 4_000
	worse.Recipe.Owned = &domain.OwnedBlueprint{ME: 5, TE: 20}
	w.recipes.cands[w.ws] = append(w.recipes.cands[w.ws], worse, better)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	// Best ME first, then best TE, then the lower item id: the first candidate (item 7001, ME 10)
	// and the other character's (item 9999, ME 10) tie; the lower item id wins.
	if r := rowOf(t, l, 1001); r.Character != w.pilot || r.ME != 10 {
		t.Fatalf("the blueprint used: %v ME %d", r.Character, r.ME)
	}
	n := 0
	for _, r := range slices.Concat(l.Ranked, l.Unranked) {
		if r.Product == 1001 {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("one row per product, got %d", n)
	}
}

// ---- the outlier flag and the finance tie-in

func TestTheOutlierFlagComparesTheAverageInstantPriceWithTheRegionalBaseline(t *testing.T) {
	w := whatPaysBest(t)
	// A sells at an average of 296.00; a baseline of 100.00 makes it an outlier.
	w.markets.baselines[application.HubPair{Station: jita, Type: 1001}] = application.HubBaseline{Known: true, Average: price(100_00)}
	w.markets.baselines[application.HubPair{Station: jita, Type: 1002}] = application.HubBaseline{Known: true, Average: price(690_00)}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if !rowOf(t, l, 1001).Outlier || rowOf(t, l, 1002).Outlier || rowOf(t, l, 1003).Outlier {
		t.Fatal("outlier flags")
	}
	// The flag never gates ranking.
	if rowOf(t, l, 1001).Group != domain.GroupRanked {
		t.Fatal("an outlier still ranks")
	}
}

func TestTheLastRealizedSaleShowsBesideTheEstimate(t *testing.T) {
	w := whatPaysBest(t)
	w.realized.by[1001] = application.RealizedSale{Type: 1001, Units: 4, Gross: price(1_200_00), Profit: amount(300_00), SoldAt: t0 - 86_400_000}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1001)
	if r.Realized == nil || r.Realized.Units != 4 || r.Realized.MarginBP != 2_500 || r.Realized.SoldAt != t0-86_400_000 {
		t.Fatalf("realized %+v", r.Realized)
	}
	if rowOf(t, l, 1002).Realized != nil {
		t.Fatal("an item with no sale shows nothing")
	}
}

// ---- dismiss, return, restore (design 4.8)

func TestADismissedRowStaysAwayUntilItsEvidenceChanges(t *testing.T) {
	w := whatPaysBest(t)
	if err := w.profit.Dismiss(bg, w.a, 1001); err != nil {
		t.Fatal(err)
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Ranked) != 1 || len(l.Dismissed) != 1 || l.Dismissed[0].Product != 1001 {
		t.Fatalf("after dismissing: ranked %d dismissed %d", len(l.Ranked), len(l.Dismissed))
	}
	// A price tick of less than 1.5 times does not bring it back.
	w.markets.set(jita, 1001, freshQuote(nil, []market.DepthLevel{lv(310_00, 20)}))
	if l, _ = w.profit.List(bg, w.a, application.ProfitView{}); len(l.Dismissed) != 1 {
		t.Fatal("a price tick brought the row back")
	}
	// A better ME is a change of structure: it returns.
	w.recipes.cands[w.ws][0].Recipe.Owned = &domain.OwnedBlueprint{ME: 9, TE: 20}
	if l, _ = w.profit.List(bg, w.a, application.ProfitView{}); len(l.Dismissed) != 0 || rowOf(t, l, 1001).Group != domain.GroupRanked {
		t.Fatal("a blueprint change did not bring the row back")
	}
}

func TestADismissedRowReturnsAtOneAndAHalfTimesItsFigure(t *testing.T) {
	w := whatPaysBest(t)
	if err := w.profit.Dismiss(bg, w.a, 1001); err != nil {
		t.Fatal(err)
	}
	// Bids of 1,000.00: gross rises far past 1.5 times the dismissed profit per hour.
	w.markets.set(jita, 1001, freshQuote(nil, []market.DepthLevel{lv(1_000_00, 20)}))
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil || len(l.Dismissed) != 0 || rowOf(t, l, 1001).Group != domain.GroupRanked {
		t.Fatalf("returned at 1.5x: dismissed %d err %v", len(l.Dismissed), err)
	}
}

func TestRestoringADismissedRowIsExplicitAndOnlyForTheWorkspace(t *testing.T) {
	w := whatPaysBest(t)
	if err := w.profit.Dismiss(bg, w.a, 1001); err != nil {
		t.Fatal(err)
	}
	if err := w.profit.Restore(bg, w.a, 1001); err != nil {
		t.Fatal(err)
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil || len(l.Dismissed) != 0 || len(l.Ranked) != 2 {
		t.Fatalf("restored: %d dismissed %d ranked %v", len(l.Dismissed), len(l.Ranked), err)
	}
	if err := w.profit.Dismiss(bg, w.a, 7_777); !errorsIsNotFound(err) {
		t.Fatalf("dismissing a product that is not in the list: %v", err)
	}
}

func errorsIsNotFound(err error) bool {
	return err != nil && err.Error() == application.ErrNotFound.Error()
}

// ---- seen: a read never writes, an explicit mark writes at most once an hour

func TestSeenIsWrittenOnlyByAnExplicitMarkAndAtMostOncePerHour(t *testing.T) {
	w := whatPaysBest(t)
	if _, err := w.profit.List(bg, w.a, application.ProfitView{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.profit.Row(bg, w.a, 1001); err != nil || w.store.writes != 0 {
		t.Fatalf("reads wrote %d rows (%v)", w.store.writes, err)
	}
	row, _ := w.profit.Row(bg, w.a, 1001)
	if row.LastSeen != nil {
		t.Fatal("the first view has no earlier one")
	}
	if wrote, err := w.profit.MarkSeen(bg, w.a, 1001); err != nil || !wrote {
		t.Fatalf("first mark: %v %v", wrote, err)
	}
	s := w.store.seen[w.ws][1001]
	if p, _ := s.Profit.Get(); p.Hundredths() != 3_321_83 {
		t.Fatalf("seen profit %v", p)
	}
	if inv, _ := s.Invested.Get(); inv.Hundredths() != 2_124_57 || s.SeenAt != t0 {
		t.Fatalf("seen invested %v at %d", inv, s.SeenAt)
	}
	w.clk.Advance(59 * time.Minute)
	if wrote, err := w.profit.MarkSeen(bg, w.a, 1001); err != nil || wrote {
		t.Fatalf("inside the hour: %v %v", wrote, err)
	}
	w.clk.Advance(2 * time.Minute)
	if wrote, err := w.profit.MarkSeen(bg, w.a, 1001); err != nil || !wrote {
		t.Fatalf("after the hour: %v %v", wrote, err)
	}
	row, err := w.profit.Row(bg, w.a, 1001)
	if err != nil || row.LastSeen == nil {
		t.Fatalf("the detail shows the last seen figures: %v", err)
	}
}

// ---- settings

func TestSettingsAreValidatedAndVersioned(t *testing.T) {
	w := newWorld(t)
	good := application.DefaultProfitSettings()
	good.Hubs, good.ValuationHub = []uint64{jita, amarr}, amarr
	v, err := w.profit.SaveSettings(bg, w.a, good, 0)
	if err != nil || v != 1 {
		t.Fatalf("save: %d %v", v, err)
	}
	got, err := w.profit.Settings(bg, w.a)
	if err != nil || got.Version != 1 || !slices.Equal(got.Hubs, []uint64{jita, amarr}) {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if _, err := w.profit.SaveSettings(bg, w.a, good, 0); err == nil || err.Error() != application.ErrConflict.Error() {
		t.Fatalf("a stale version: %v", err)
	}
	cap := func() *money.Price { p := price(1); return &p }
	for name, mod := range map[string]func(*application.ProfitSettings){
		"objective":     func(s *application.ProfitSettings) { s.Objective = "x" },
		"basis":         func(s *application.ProfitSettings) { s.Basis = "x" },
		"runs low":      func(s *application.ProfitSettings) { s.BatchRuns = 0 },
		"runs high":     func(s *application.ProfitSettings) { s.BatchRuns = 1001 },
		"four hubs":     func(s *application.ProfitSettings) { s.Hubs = []uint64{1, 2, 3, 4}; s.ValuationHub = 1 },
		"duplicate hub": func(s *application.ProfitSettings) { s.Hubs = []uint64{jita, jita}; s.ValuationHub = jita },
		"valuation off": func(s *application.ProfitSettings) { s.ValuationHub = dodixi },
		"valuation alone": func(s *application.ProfitSettings) {
			s.Hubs, s.ValuationHub = nil, jita
		},
		"zero cap": func(s *application.ProfitSettings) { c := price(0); s.ExposureCap = &c },
		"margin":   func(s *application.ProfitSettings) { m := uint64(1 << 40); s.MinMarginBP = &m },
	} {
		s := good
		mod(&s)
		if _, err := w.profit.SaveSettings(bg, w.a, s, 1); !isInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	_ = cap
}

func TestSavingSettingsReplacesTheMarketHoldWhole(t *testing.T) {
	w := whatPaysBest(t)
	holder := "planning:profit:" + w.ws.String()
	s, _ := w.profit.Settings(bg, w.a)
	s.Hubs, s.ValuationHub = []uint64{jita, amarr}, jita
	if _, err := w.profit.SaveSettings(bg, w.a, s, s.Version); err != nil {
		t.Fatal(err)
	}
	h := w.markets.held[holder]
	if !slices.Equal(h.Hubs, []uint64{jita, amarr}) || !slices.Contains(h.Types, id.Type(1001)) || !slices.Contains(h.Types, trit) {
		t.Fatalf("hold after saving: %+v", h)
	}
	// Removing the last hub releases the holder.
	s.Hubs, s.ValuationHub = nil, 0
	if _, err := w.profit.SaveSettings(bg, w.a, s, s.Version+1); err != nil {
		t.Fatal(err)
	}
	if _, held := w.markets.held[holder]; held || !slices.Contains(w.markets.releases, holder) {
		t.Fatal("the holder was not released")
	}
}

// ---- the holder

func TestTheHolderIsReplacedWholeOnAChangeAndRestoredAtStart(t *testing.T) {
	w := whatPaysBest(t)
	holder := "planning:profit:" + w.ws.String()
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 1001}); err != nil {
		t.Fatal(err)
	}
	first, ok := w.markets.held[holder]
	if !ok || !slices.Contains(first.Types, id.Type(1001)) || !slices.Contains(first.Types, iso) {
		t.Fatalf("after a change the holder holds the evaluated markets: %+v", first)
	}
	if !slices.IsSorted(first.Types) {
		t.Fatalf("types are held in a fixed order: %v", first.Types)
	}
	// A Redis wipe or a restart: the process forgets what it held. The repair holds them again.
	w.markets.held = map[string]holdCall{}
	w.rebuild(nil)
	n, err := w.profit.RestoreHolds(bg)
	if err != nil || n != 1 {
		t.Fatalf("restored %d: %v", n, err)
	}
	if h := w.markets.held[holder]; !slices.Equal(h.Types, first.Types) || !slices.Equal(h.Hubs, first.Hubs) {
		t.Fatalf("restored %+v, want %+v", h, first)
	}
}

func TestEmptyingTheCandidateSetReleasesTheHolder(t *testing.T) {
	w := whatPaysBest(t)
	holder := "planning:profit:" + w.ws.String()
	if _, err := w.profit.List(bg, w.a, application.ProfitView{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.markets.held[holder]; !ok {
		t.Fatal("the list holds the markets it needs")
	}
	w.recipes.cands[w.ws] = nil
	if err := w.profit.HoldMarkets(bg, w.a); err != nil {
		t.Fatal(err)
	}
	if _, ok := w.markets.held[holder]; ok || !slices.Contains(w.markets.releases, holder) {
		t.Fatal("no candidates must release the holder")
	}
}

// Repeating a list with nothing changed does not repeat the hold (a hold is a transaction of
// seconds at 600 markets).
func TestAnUnchangedListDoesNotHoldAgain(t *testing.T) {
	w := whatPaysBest(t)
	for i := 0; i < 3; i++ {
		if _, err := w.profit.List(bg, w.a, application.ProfitView{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.markets.holds) != 1 {
		t.Fatalf("%d holds for three identical reads", len(w.markets.holds))
	}
}

// A hold that fails is logged; the read still answers from what was collected.
func TestAFailedHoldDoesNotFailTheRead(t *testing.T) {
	w := whatPaysBest(t)
	w.markets.holdErr = fmt.Errorf("market data: %w", errBoom)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil || len(l.Ranked) != 2 {
		t.Fatalf("read with a failing hold: %v, %d ranked", err, len(l.Ranked))
	}
}

func installJobFor(w *world, blueprint id.Type) *application.InstallJob {
	for i := range w.installs.jobs {
		if w.installs.jobs[i].Blueprint == blueprint {
			return &w.installs.jobs[i]
		}
	}
	return nil
}
