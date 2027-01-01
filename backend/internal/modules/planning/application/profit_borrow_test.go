package application_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ---- a watchlist row borrows a character's skills (ADR 0047, amendment T11)
//
// The product 1008 is watched with ME 10 and TE 20 and built in batches of 10 runs of 1 unit.
// Materials: 10 runs x 10 trit x 90 % = 90 trit a batch, 30 from free stock at the best bid (30 x 4.00 =
// 120.00) and 60 from the asks (40 x 5.00 + 20 x 6.00 = 320.00), 440.00 in all. The install quote
// of the fake is 100.00 and 3,600 s, so 540.00 is invested. The 10 units sell into one bid level of
// 800.00: gross 8,000.00.

func watchedWorld(t testing.TB) *world {
	w := newWorld(t)
	w.settings(nil)
	w.standardBook()
	w.atHome(trit, 30)
	w.watchable(1008, 2008, mat(trit, 10))
	w.markets.set(jita, 1008, freshQuote(nil, []market.DepthLevel{lv(800_00, 100)}))
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 1008, AssumedME: 10, AssumedTE: 20}); err != nil {
		t.Fatal(err)
	}
	return w
}

func list(t testing.TB, w *world) application.ProfitList {
	t.Helper()
	l, err := w.profit.List(bg, w.a, application.ProfitView{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestAnUnownedWatchlistRowBorrowsTheBuildCharactersSkillsAndRanks(t *testing.T) {
	w := watchedWorld(t)
	r := rowOf(t, list(t, w), 1008)
	// Still a what-if: not owned, no goal, no owner.
	if r.Owned || r.CanBuild || !r.Watched || r.Character != (id.Character{}) {
		t.Fatalf("owned %v can build %v watched %v owner %v", r.Owned, r.CanBuild, r.Watched, r.Character)
	}
	if r.BorrowedFrom != w.pilot {
		t.Fatalf("borrowed from %v, want the build character %v", r.BorrowedFrom, w.pilot)
	}
	if r.Group != domain.GroupRanked {
		t.Fatalf("group %v reasons %v", r.Group, r.Reasons)
	}
	wantHundredths(t, "materials", figureTotal(t, r.Materials), 440_00)
	wantHundredths(t, "invested", figureTotal(t, r.Invested), 540_00)
	wantHundredths(t, "gross", figureTotal(t, r.Sale.Gross), 8_000_00)
	// The pilot's sales tax is 8 %: 640.00, so 7,360.00 nets and 6,820.00 is the profit.
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 640_00)
	p, ok := r.Profit.Amount()
	if !ok || p.Hundredths() != 6_820_00 {
		t.Fatalf("profit %v %v", p, ok)
	}
	if v, ok := r.Figures.PerHour.Value(); !ok || v != 682_000 {
		t.Fatalf("per hour %d %v", v, ok)
	}
	if v, ok := r.Figures.MarginBP.Value(); !ok || v != 126_296 {
		t.Fatalf("margin %d %v", v, ok)
	}
	// The install quote is asked for with the ME and TE assumed and the borrowed character, for time.
	j := installJobFor(w, 2008)
	if j == nil || j.ME != 10 || j.TE != 20 || j.Character != w.pilot {
		t.Fatalf("install job %+v", j)
	}
}

func TestAChosenCharacterOverridesTheDefaultAndItsRatesPriceTheRow(t *testing.T) {
	w := watchedWorld(t)
	other := char(t, 90_000_002)
	w.selling.rates[other] = application.FeeRates{Known: true, SalesTaxBP: 1000, BrokerFeeBP: 0}
	w.settings(func(s *application.ProfitSettings) { s.FeeCharacter = other })
	r := rowOf(t, list(t, w), 1008)
	if r.BorrowedFrom != other || r.Group != domain.GroupRanked {
		t.Fatalf("borrowed %v group %v", r.BorrowedFrom, r.Group)
	}
	// 10 % of 8,000.00 is 800.00, so 7,200.00 nets and 6,660.00 is the profit.
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 800_00)
	if p, _ := r.Profit.Amount(); p.Hundredths() != 6_660_00 {
		t.Fatalf("profit %d", p.Hundredths())
	}
	if j := installJobFor(w, 2008); j == nil || j.Character != other {
		t.Fatalf("install job %+v", j)
	}
}

// A chosen character is the pilot's word: with no skills the row stays unknown, and it is not
// silently moved to another character.
func TestAChosenCharacterWithNoSkillsKeepsTheRowUnrankedAndLabelled(t *testing.T) {
	w := watchedWorld(t)
	bare := char(t, 90_000_003)
	w.settings(func(s *application.ProfitSettings) { s.FeeCharacter = bare })
	r := rowOf(t, list(t, w), 1008)
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoFeeRate) || r.BorrowedFrom != bare {
		t.Fatalf("group %v reasons %v borrowed %v", r.Group, r.Reasons, r.BorrowedFrom)
	}
	// Profit before fees: 8,000.00 less 540.00.
	if p, ok := r.BeforeFees.Amount(); !ok || p.Hundredths() != 7_460_00 {
		t.Fatalf("before fees %v %v", p, ok)
	}
}

func TestStaleSkillsOfTheBorrowedCharacterNeverRank(t *testing.T) {
	w := watchedWorld(t)
	w.selling.rates[w.pilot] = application.FeeRates{Known: true, SalesTaxBP: 800, BrokerFeeBP: 300, Stale: true}
	r := rowOf(t, list(t, w), 1008)
	if r.Group != domain.GroupStale || !hasReason(r.Reasons, domain.ReasonStaleSkills) {
		t.Fatalf("group %v reasons %v", r.Group, r.Reasons)
	}
	// The fee itself is exact: 8 % of 8,000.00.
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 640_00)
}

func TestWithNoCharacterWithSkillsTheWatchlistRowKeepsNoFeeRate(t *testing.T) {
	w := watchedWorld(t)
	delete(w.selling.rates, w.pilot)
	r := rowOf(t, list(t, w), 1008)
	if r.Group != domain.GroupCannotTell || !hasReason(r.Reasons, domain.ReasonNoFeeRate) || r.Owned || r.CanBuild {
		t.Fatalf("group %v reasons %v", r.Group, r.Reasons)
	}
	if p, ok := r.BeforeFees.Amount(); !ok || p.Hundredths() != 7_460_00 {
		t.Fatalf("before fees %v %v", p, ok)
	}
}

// With no choice and no build character the default is the lowest character id among the owners of
// a blueprint whose rates are known and fresh.
func TestTheDefaultIsTheLowestOwnerWithFreshSkillsWhenThereIsNoBuildCharacter(t *testing.T) {
	w := watchedWorld(t)
	w.settings(func(s *application.ProfitSettings) { s.HasBuild = false })
	bare, skilled := char(t, 90_000_000), char(t, 90_000_005)
	w.selling.rates[skilled] = application.FeeRates{Known: true, SalesTaxBP: 500, BrokerFeeBP: 300}
	w.owned(1101, 2101, 1, mat(trit, 1)).Character = bare
	w.owned(1102, 2102, 1, mat(trit, 1)).Character = skilled
	w.markets.set(jita, 1101, freshQuote(nil, []market.DepthLevel{lv(10_00, 5)}))
	w.markets.set(jita, 1102, freshQuote(nil, []market.DepthLevel{lv(10_00, 5)}))
	l := list(t, w)
	r := rowOf(t, l, 1008)
	if r.BorrowedFrom != skilled || r.Group != domain.GroupRanked {
		t.Fatalf("borrowed %v group %v", r.BorrowedFrom, r.Group)
	}
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 400_00) // 5 % of 8,000.00
	// The detail read picks the same character as the list.
	d, err := w.profit.Row(bg, w.a, 1008)
	if err != nil || d.BorrowedFrom != skilled || d.Group != domain.GroupRanked {
		t.Fatalf("detail %v %v %v", d.BorrowedFrom, d.Group, err)
	}
}

// An owned blueprint keeps its owner's rates whatever is chosen, and carries no borrowed character.
func TestAnOwnedRowIgnoresTheChosenCharacter(t *testing.T) {
	w := whatPaysBest(t)
	other := char(t, 90_000_002)
	w.selling.rates[other] = application.FeeRates{Known: true, SalesTaxBP: 2000, BrokerFeeBP: 0}
	w.settings(func(s *application.ProfitSettings) { s.FeeCharacter = other })
	w.standardBook()
	r := rowOf(t, list(t, w), 1001)
	wantHundredths(t, "fees", figureTotal(t, r.Sale.Fees), 473_60)
	if r.BorrowedFrom != (id.Character{}) || r.Character != w.pilot {
		t.Fatalf("borrowed %v owner %v", r.BorrowedFrom, r.Character)
	}
}

// Changing the borrowed character changes the row's structure, so a dismissal of it ends.
func TestChangingTheBorrowedCharacterChangesTheFingerprint(t *testing.T) {
	w := watchedWorld(t)
	before := rowOf(t, list(t, w), 1008).Fingerprint
	other := char(t, 90_000_002)
	w.selling.rates[other] = application.FeeRates{Known: true, SalesTaxBP: 1000}
	w.settings(func(s *application.ProfitSettings) { s.FeeCharacter = other })
	if after := rowOf(t, list(t, w), 1008).Fingerprint; after == before {
		t.Fatal("the fingerprint did not change with the borrowed character")
	}
}
