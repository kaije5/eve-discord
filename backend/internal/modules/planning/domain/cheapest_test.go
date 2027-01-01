package domain_test

import (
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Cheapest is the figure the pilot would buy: the lowest complete one; failing that the partial
// one with the fewest unpriced units; failing that unknown carrying every reason.
func TestCheapestTakesTheLowestCompleteFigure(t *testing.T) {
	figs := []domain.Figure{
		domain.CompleteFigure(price(t, 900), true),
		domain.CompleteFigure(price(t, 700), false, domain.ReasonPriceStale),
		domain.CompleteFigure(price(t, 800), true),
		domain.PartialFigure(price(t, 100), 1, true),
	}
	got := domain.Cheapest(figs)
	if total, ok := got.Total(); !ok || total.Hundredths() != 700 || got.Fresh() {
		t.Fatalf("the lowest complete figure wins, its own freshness kept: %v %v", total, ok)
	}
}

func TestCheapestKeepsTheFirstOfTwoEqualCompleteFigures(t *testing.T) {
	figs := []domain.Figure{
		domain.CompleteFigure(price(t, 500), false, domain.ReasonPriceStale),
		domain.CompleteFigure(price(t, 500), true),
	}
	if got := domain.Cheapest(figs); got.Fresh() {
		t.Fatal("a tie keeps the first figure, the order of the hubs")
	}
}

func TestCheapestWithNoCompleteFigureTakesThePartialWithFewestUnpricedUnits(t *testing.T) {
	figs := []domain.Figure{
		domain.UnknownFigure(domain.ReasonNoPrice),
		domain.PartialFigure(price(t, 100), 9, true, domain.ReasonLadderTooShort),
		domain.PartialFigure(price(t, 50), 3, true, domain.ReasonLadderTooShort),
		domain.PartialFigure(price(t, 70), 3, true, domain.ReasonLadderTooShort),
	}
	got := domain.Cheapest(figs)
	if p, ok := got.Priced(); got.State() != domain.Partial || !ok || got.Unpriced() != 3 || p.Hundredths() != 50 {
		t.Fatalf("fewest unpriced units, first on a tie: %v %v %v", got.State(), got.Unpriced(), p)
	}
}

func TestCheapestWithNothingPricedIsUnknownWithEveryReason(t *testing.T) {
	got := domain.Cheapest([]domain.Figure{
		domain.UnknownFigure(domain.ReasonNoPrice),
		domain.UnknownFigure(domain.ReasonPriceStale, domain.ReasonNoPrice),
	})
	want := []domain.Reason{domain.ReasonNoPrice, domain.ReasonPriceStale}
	if got.State() != domain.Unknown || !sameReasons(got.Reasons(), want) {
		t.Fatalf("unknown with every reason: %v %v", got.State(), got.Reasons())
	}
}

func TestCheapestWithNoHubIsUnknownNoHub(t *testing.T) {
	for _, figs := range [][]domain.Figure{nil, {}} {
		got := domain.Cheapest(figs)
		if got.State() != domain.Unknown || !reflect.DeepEqual(got.Reasons(), []domain.Reason{domain.ReasonNoHub}) {
			t.Fatalf("no hub: %v %v", got.State(), got.Reasons())
		}
	}
}

func TestMustTotalIsTheTotalInHundredths(t *testing.T) {
	f := domain.CompleteFigure(price(t, 1_234), true)
	if got := domain.MustTotal(f); got != 1_234 {
		t.Fatalf("total: %d", got)
	}
	if got := domain.MustTotal(domain.UnknownFigure()); got != 0 {
		t.Fatalf("an unknown figure has no total, MustTotal is only for a complete one: %d", got)
	}
}

func sameReasons(a, b []domain.Reason) bool {
	seen := map[domain.Reason]int{}
	for _, r := range a {
		seen[r]++
	}
	for _, r := range b {
		seen[r]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return len(a) == len(b)
}
