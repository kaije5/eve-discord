package application_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

var bg = context.Background()

// whatPaysBest builds design section 7, products A to E and the waiting one, over invented books.
//
//	A 1001: 20 units, materials from stock and asks, sold into two bid levels: the best row.
//	F 1002: profitable but smaller per hour.
//	B 1003: a material has no price.
//	C 1004: the bids absorb only 6 of 10 units.
//	D 1005: the sale price is older than the market limit.
//	E 1006: a loss.
//	W 1007: nothing collected yet.
func whatPaysBest(t testing.TB) *world {
	w := newWorld(t)
	w.settings(nil)
	w.standardBook()
	w.atHome(trit, 30)
	a := w.owned(1001, 2001, 2, mat(trit, 10), mat(pye, 5))
	_ = a
	w.owned(1002, 2002, 1, mat(trit, 100)).Recipe.Owned = &domain.OwnedBlueprint{}
	w.owned(1003, 2003, 1, mat(iso, 1))
	w.owned(1004, 2004, 1, mat(trit, 1))
	w.owned(1005, 2005, 1, mat(trit, 1))
	w.owned(1006, 2006, 1, mat(trit, 1))
	w.owned(1007, 2007, 1, mat(trit, 1))
	w.installs.by[2001] = application.InstallQuote{Cost: money.Known(price(1_234_57)), Seconds: money.Known(uint64(7200))}
	w.markets.set(jita, 1001, freshQuote([]market.DepthLevel{lv(320_00, 5)}, []market.DepthLevel{lv(300_00, 12), lv(290_00, 20)}))
	w.markets.set(jita, 1002, freshQuote(nil, []market.DepthLevel{lv(700_00, 10)}))
	w.markets.set(jita, iso, freshQuote(nil, nil)) // quoted, but nobody sells it: no price
	w.markets.set(jita, 1003, freshQuote(nil, []market.DepthLevel{lv(500_00, 100)}))
	w.markets.set(jita, 1004, freshQuote(nil, []market.DepthLevel{lv(50_00, 6)}))
	w.markets.set(jita, 1005, staleQuote(nil, []market.DepthLevel{lv(900_00, 100)}))
	w.markets.set(jita, 1006, freshQuote(nil, []market.DepthLevel{lv(1_00, 100)}))
	return w
}

func rowOf(t testing.TB, l application.ProfitList, product id.Type) application.ProfitRow {
	t.Helper()
	for _, r := range slices.Concat(l.Ranked, l.Unranked, l.Dismissed) {
		if r.Product == product {
			return r
		}
	}
	t.Fatalf("product %d is in no group of the list", product)
	return application.ProfitRow{}
}

func hasReason(rs []domain.Reason, want domain.Reason) bool { return slices.Contains(rs, want) }

// Section 7, step 2: every figure of the best row equals the hand-computed value to the hundredth.
func TestTheBestRowIsPricedToTheHundredthAndRankedFirst(t *testing.T) {
	w := whatPaysBest(t)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Ranked) != 2 || l.Ranked[0].Product != 1001 || l.Ranked[1].Product != 1002 {
		t.Fatalf("ranked order: %+v", l.Ranked)
	}
	r := l.Ranked[0]
	if r.Runs != 10 || r.Units != 20 || r.Absorbed != 20 || r.Hub != jita || !r.Owned || !r.CanBuild || r.Character != w.pilot || r.ME != 10 || r.TE != 20 {
		t.Fatalf("batch facts: %+v", r)
	}
	// Materials: 30 trit from stock at the best bid (30 x 4.00), 60 trit from the asks (40 x 5.00 +
	// 20 x 6.00), 45 pyerite (45 x 10.00): 120.00 + 320.00 + 450.00.
	wantHundredths(t, "materials", figureTotal(t, r.Materials), 890_00)
	wantHundredths(t, "install", figureTotal(t, r.Install), 1_234_57)
	wantHundredths(t, "invested", figureTotal(t, r.Invested), 2_124_57)
	// Sale: 12 x 300.00 + 8 x 290.00, sales tax 8 % rounded up.
	wantHundredths(t, "gross", figureTotal(t, r.Sale.Gross), 5_920_00)
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 473_60)
	net, ok := r.Sale.Net.Amount()
	if !ok || net.Hundredths() != 5_446_40 {
		t.Fatalf("net %v %v", net, ok)
	}
	p, ok := r.Profit.Amount()
	if !ok || p.Hundredths() != 3_321_83 {
		t.Fatalf("profit %v %v", p, ok)
	}
	if v, ok := r.Figures.PerHour.Value(); !ok || v != 166_091 {
		t.Fatalf("per hour %d %v", v, ok)
	}
	if v, ok := r.Figures.MarginBP.Value(); !ok || v != 15_635 {
		t.Fatalf("margin %d %v", v, ok)
	}
	if r.Quality != domain.QualityComplete || r.Group != domain.GroupRanked {
		t.Fatalf("quality %v group %v", r.Quality, r.Group)
	}
	// The listed price is a second figure: 20 x 320.00 less 8 % and 3 % of it.
	lp, ok := r.OtherProfit.Amount()
	if !ok || lp.Hundredths() != 3_571_43 || r.Other.Basis != domain.SaleListed {
		t.Fatalf("listed profit %v %v basis %v", lp, ok, r.Other.Basis)
	}
	second := l.Ranked[1]
	if p, _ := second.Profit.Amount(); p.Hundredths() != 440_00 {
		t.Fatalf("second row profit %v", p)
	}
	if v, _ := second.Figures.PerHour.Value(); v != 44_000 {
		t.Fatalf("second per hour %d", v)
	}
}

func figureTotal(t testing.TB, f domain.Figure) int64 {
	t.Helper()
	v, ok := f.Total()
	if !ok {
		t.Fatalf("figure is %v with %v", f.State(), f.Reasons())
	}
	return v.Hundredths()
}

func wantHundredths(t testing.TB, name string, got, want int64) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %d, want %d", name, got, want)
	}
}

func TestTheUnrankedRowsAreInNamedGroupsWithTheirReasons(t *testing.T) {
	w := whatPaysBest(t)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		product id.Type
		group   domain.Group
		reason  domain.Reason
	}{
		{1003, domain.GroupCannotTell, domain.ReasonNoPrice},
		{1004, domain.GroupPartial, domain.ReasonBatchNotAbsorbed},
		{1005, domain.GroupStale, domain.ReasonPriceStale},
		{1006, domain.GroupLoses, ""},
		{1007, domain.GroupWaiting, ""},
	}
	for _, c := range cases {
		r := rowOf(t, l, c.product)
		if r.Group != c.group {
			t.Errorf("product %d: group %v, want %v (reasons %v)", c.product, r.Group, c.group, r.Reasons)
		}
		if c.reason != "" && !hasReason(r.Reasons, c.reason) {
			t.Errorf("product %d: reasons %v lack %v", c.product, r.Reasons, c.reason)
		}
	}
	if got := rowOf(t, l, 1004).Absorbed; got != 6 {
		t.Errorf("partial row absorbed %d units, want 6", got)
	}
	// The row with no price names the material that has none.
	if lines := rowOf(t, l, 1003).Lines; len(lines) != 1 || lines[0].Type != iso || lines[0].Cost.State() != domain.Unknown {
		t.Errorf("the unpriced material is named: %+v", lines)
	}
	stale := rowOf(t, l, 1005)
	if stale.Quality != domain.QualityStale || stale.Profit.Fresh() {
		t.Errorf("stale quality %v fresh %v", stale.Quality, stale.Profit.Fresh())
	}
	// Loses: a known negative profit is shown, not hidden.
	if p, ok := rowOf(t, l, 1006).Profit.Amount(); !ok || p.Hundredths() >= 0 {
		t.Errorf("the losing row shows its loss: %v %v", p, ok)
	}
	for _, r := range l.Unranked {
		if r.Group == domain.GroupRanked {
			t.Errorf("ranked row in the unranked list: %d", r.Product)
		}
	}
}

// Section 7, step 5: the clock moves, a new collection arrives, and the stale row ranks.
func TestAStaleRowRanksOnceANewCollectionArrives(t *testing.T) {
	w := whatPaysBest(t)
	w.markets.set(jita, 1005, freshQuote(nil, []market.DepthLevel{lv(900_00, 100)}))
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if r := rowOf(t, l, 1005); r.Group != domain.GroupRanked {
		t.Fatalf("a fresh price ranks the row: %v %v", r.Group, r.Reasons)
	}
}

func TestEveryRowCarriesTheFormulaLabelWhileTheFormulaIsUnchecked(t *testing.T) {
	w := whatPaysBest(t)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if l.Formula != kindustry.NotYetChecked || l.Label != kindustry.FormulaUncheckedLabel {
		t.Fatalf("list label %v %q", l.Formula, l.Label)
	}
	for _, r := range slices.Concat(l.Ranked, l.Unranked) {
		if r.Formula != kindustry.NotYetChecked || r.Label != kindustry.FormulaUncheckedLabel {
			t.Errorf("row %d has no label: %v %q", r.Product, r.Formula, r.Label)
		}
	}
	w.rebuild(func(d *application.ProfitDeps) { d.Formula = kindustry.FormulaVersion })
	l, err = w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if l.Formula != kindustry.Checked || l.Label != "" || l.Ranked[0].Label != "" {
		t.Fatalf("a checked formula carries no label: %v %q %q", l.Formula, l.Label, l.Ranked[0].Label)
	}
}

// The objective decides the order; a view override does not save anything.
func TestTheObjectiveOfTheViewSortsTheListAndIsNotSaved(t *testing.T) {
	w := whatPaysBest(t)
	l, err := w.profit.List(bg, w.a, application.ProfitView{Objective: application.ObjectiveMargin})
	if err != nil {
		t.Fatal(err)
	}
	// A: margin 15,635 bp, F: 733 bp.
	if l.Ranked[0].Product != 1001 {
		t.Fatalf("margin order: %d first", l.Ranked[0].Product)
	}
	l, err = w.profit.List(bg, w.a, application.ProfitView{Objective: application.ObjectiveBatchProfit})
	if err != nil || l.Ranked[0].Product != 1001 {
		t.Fatalf("batch profit order: %v", err)
	}
	if w.store.writes != 0 {
		t.Fatalf("a read wrote %d rows", w.store.writes)
	}
	if _, err := w.profit.List(bg, w.a, application.ProfitView{Objective: "bogus"}); !isInvalid(err) {
		t.Fatalf("an unknown objective: %v", err)
	}
}

func isInvalid(err error) bool {
	var inv application.Invalid
	return errors.As(err, &inv)
}

// The listed basis ranks by the listed profit: the second figure becomes the first.
func TestTheListedBasisRanksByTheListedPrice(t *testing.T) {
	w := whatPaysBest(t)
	l, err := w.profit.List(bg, w.a, application.ProfitView{Basis: application.BasisListed})
	if err != nil {
		t.Fatal(err)
	}
	r := l.Ranked[0]
	if p, _ := r.Profit.Amount(); r.Sale.Basis != domain.SaleListed || p.Hundredths() != 3_571_43 {
		t.Fatalf("listed headline: %v %v", r.Sale.Basis, p)
	}
	if p, _ := r.OtherProfit.Amount(); p.Hundredths() != 3_321_83 || r.Other.Basis != domain.SaleInstant {
		t.Fatalf("instant second: %v", p)
	}
}

// Section 4.4 and the ranking rule: a known fee from stale skills keeps the exact figure but not
// the rank.
func TestFeesFromStaleSkillsTakeTheRowOutOfTheRanking(t *testing.T) {
	w := whatPaysBest(t)
	w.selling.rates[w.pilot] = application.FeeRates{Known: true, SalesTaxBP: 800, BrokerFeeBP: 300, Stale: true}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1001)
	if r.Group != domain.GroupStale || !hasReason(r.Reasons, domain.ReasonStaleSkills) {
		t.Fatalf("stale skills: %v %v", r.Group, r.Reasons)
	}
	if p, ok := r.Profit.Amount(); !ok || p.Hundredths() != 3_321_83 {
		t.Fatalf("the figure stays exact: %v %v", p, ok)
	}
}

// A switched-off neighbour gives the matching unknown reason for the rows that need it, never a
// failure of the whole list and never a guess.
func TestASwitchedOffNeighbourGivesTheMatchingUnknownReason(t *testing.T) {
	w := whatPaysBest(t)
	w.rebuild(func(d *application.ProfitDeps) { d.Installs, d.Selling = nil, nil })
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Ranked) != 0 {
		t.Fatalf("nothing ranks without install costs and fees: %d", len(l.Ranked))
	}
	r := rowOf(t, l, 1001)
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoFacilityProfile) || !hasReason(r.Reasons, domain.ReasonNoFeeRate) {
		t.Fatalf("reasons %v group %v", r.Reasons, r.Group)
	}
	// With the fee unknown the profit before fees is shown, labelled by its own field, never ranked.
	if p, ok := r.BeforeFees.Priced(); ok && p.Hundredths() == 0 {
		t.Fatalf("profit before fees must not be zero: %v", p)
	}
}

// A blueprint of an unknown owner's skills or no skills: fees unknown, profit before fees shown.
func TestMissingSkillsLeaveTheFeeUnknownAndShowProfitBeforeFees(t *testing.T) {
	w := whatPaysBest(t)
	delete(w.selling.rates, w.pilot)
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1001)
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoFeeRate) {
		t.Fatalf("no skills: %v %v", r.Group, r.Reasons)
	}
	bf, ok := r.BeforeFees.Amount()
	if !ok || bf.Hundredths() != 5_920_00-2_124_57 {
		t.Fatalf("profit before fees %v %v", bf, ok)
	}
}

// Port failures fail the read; none is read as empty stock, empty prices or no skills.
func TestAFailedNeighbourFailsTheReadAndIsNeverReadAsEmpty(t *testing.T) {
	for name, mod := range map[string]func(*world){
		"recipes":  func(w *world) { w.recipes.err = errBoom },
		"ladders":  func(w *world) { w.markets.ladderErr = errBoom },
		"stock":    func(w *world) { w.stock.err = errBoom },
		"selling":  func(w *world) { w.selling.err = errBoom },
		"installs": func(w *world) { w.installs.err = errBoom },
		"realized": func(w *world) { w.realized.err = errBoom },
		"store":    func(w *world) { w.store.failRead = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			w := whatPaysBest(t)
			mod(w)
			w.rebuild(nil)
			l, err := w.profit.List(bg, w.a, application.ProfitView{})
			if !errors.Is(err, application.ErrUnavailable) && !errors.Is(err, errBoom) {
				t.Fatalf("want a failure, got %v with %d rows", err, len(l.Ranked)+len(l.Unranked))
			}
			if len(l.Ranked)+len(l.Unranked) != 0 {
				t.Fatal("a failed read returned rows")
			}
		})
	}
}

// Without a hub the list says so instead of guessing one.
func TestWithNoHubTheListIsNotConfiguredAndReadsNothing(t *testing.T) {
	w := whatPaysBest(t)
	w.store.settings = map[id.Workspace]application.ProfitSettings{}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if l.Configured || len(l.Ranked)+len(l.Unranked) != 0 || w.markets.ladderN != 0 {
		t.Fatalf("configured %v rows %d ladder reads %d", l.Configured, len(l.Ranked)+len(l.Unranked), w.markets.ladderN)
	}
}

// Free stock is valued at what it would sell for, and only at the build location; with none set the
// stock is not considered.
func TestStockCountsOnlyAtTheBuildLocation(t *testing.T) {
	w := whatPaysBest(t)
	w.settings(func(s *application.ProfitSettings) { s.HasBuild = false })
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	// 90 trit now all from the asks: 40 x 5.00 + 50 x 6.00 = 500.00, and 450.00 pyerite.
	wantHundredths(t, "materials", figureTotal(t, rowOf(t, l, 1001).Materials), 950_00)
}

// The ladders of one list are read in one batch however many rows and hubs there are.
func TestTheLaddersOfTheWholeListAreOneBatchRead(t *testing.T) {
	w := whatPaysBest(t)
	if _, err := w.profit.List(bg, w.a, application.ProfitView{}); err != nil {
		t.Fatal(err)
	}
	if w.markets.ladderN != 1 {
		t.Fatalf("%d ladder reads, want one batch", w.markets.ladderN)
	}
}

// Section 7, step 11: another workspace sees none of it.
func TestAnotherWorkspaceSeesNoneOfIt(t *testing.T) {
	w := whatPaysBest(t)
	other := wsOf(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	s := application.DefaultProfitSettings()
	s.Hubs, s.ValuationHub = []uint64{jita}, jita
	w.store.settings[other] = withVersion(s, 1)
	l, err := w.profit.List(bg, actorFor(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Ranked)+len(l.Unranked)+len(l.Dismissed) != 0 {
		t.Fatalf("the other workspace saw %d rows", len(l.Ranked)+len(l.Unranked))
	}
}

// Stock somewhere else, or another pilot's, is not the build location's stock: it is not used.
func TestStockElsewhereIsNotUsed(t *testing.T) {
	w := whatPaysBest(t)
	w.stock.free[pye] = []application.FreeGroup{
		{Key: inventory.GroupKey{Source: inventory.CharacterSource(w.pilot), LocationID: homeLocation + 1, TypeID: pye}, Free: 1000},
		{Key: inventory.GroupKey{Source: inventory.ManualSource(), LocationID: homeLocation, TypeID: pye}, Free: 1000},
	}
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	r := rowOf(t, l, 1001)
	wantHundredths(t, "materials", figureTotal(t, r.Materials), 890_00)
	for _, line := range r.Lines {
		if line.Type == pye && line.FromStock != 0 {
			t.Fatalf("pyerite taken from stock that is not at the build location: %d", line.FromStock)
		}
	}
}
