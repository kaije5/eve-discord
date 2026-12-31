package domain_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// A built part is shared by its parents. A parent's share of the part's cost is the cost times its
// need over the part's quantity, rounded up, so the shares never add up to less than the cost.
func TestScaleTakesAParentsShareRoundedUp(t *testing.T) {
	whole := domain.CompleteFigure(price(t, 1_000), true)
	got := whole.Scale(1, 3)
	if total, ok := got.Total(); !ok || total.Hundredths() != 334 || !got.Fresh() {
		t.Fatalf("1/3 of 10.00 is 3.34 rounded up: %v %v", total, ok)
	}
	if got := whole.Scale(3, 3); got.State() != domain.Complete {
		t.Fatalf("the whole share stays whole: %v", got.State())
	}
}

func TestScaleKeepsWhatIsUnknownUnknownAndWhatIsPartialPartial(t *testing.T) {
	if got := domain.UnknownFigure(domain.ReasonNoPrice).Scale(1, 2); got.State() != domain.Unknown || len(got.Reasons()) != 1 {
		t.Fatalf("an unknown share is unknown, never zero: %v", got.State())
	}
	got := domain.PartialFigure(price(t, 500), 7, false, domain.ReasonLadderTooShort).Scale(1, 2)
	if p, ok := got.Priced(); got.State() != domain.Partial || !ok || p.Hundredths() != 250 || got.Fresh() {
		t.Fatalf("partial share: %v %v", got.State(), p)
	}
}

func TestScaleThatDoesNotFitIsUnknownNeverWrapped(t *testing.T) {
	huge := domain.CompleteFigure(price(t, 1<<62), true)
	if got := huge.Scale(1<<40, 1); got.State() != domain.Unknown || got.Reasons()[0] != domain.ReasonTooLarge {
		t.Fatalf("overflow: %v %v", got.State(), got.Reasons())
	}
	if got := huge.Scale(1, 0); got.State() != domain.Unknown {
		t.Fatalf("a zero denominator: %v", got.State())
	}
}
