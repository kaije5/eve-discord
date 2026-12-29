package domain_test

import (
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

type fataler interface {
	Helper()
	Fatal(args ...any)
}

func isk(h int64) *money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return &p
}

func absolute(t fataler, h int64, d domain.Direction) domain.Threshold {
	t.Helper()
	th, err := domain.AbsoluteThreshold(*isk(h), d)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func alert(t fataler, th domain.Threshold, repeat bool, cooldownMs uint64, hysteresis string) *domain.Alert {
	t.Helper()
	h, err := domain.ParseDecimal(hysteresis)
	if err != nil {
		t.Fatal(err)
	}
	a, err := domain.NewAlert(th, repeat, cooldownMs, h)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestDeviationIsExactAndUndefinedWithoutAPositiveAverage(t *testing.T) {
	d, ok := domain.Deviation(*isk(115), *isk(100))
	if !ok || d.String() != "15" {
		t.Fatalf("115 vs 100 = %v ok=%v", d, ok)
	}
	d, ok = domain.Deviation(*isk(90), *isk(100))
	if !ok || d.String() != "-10" {
		t.Fatalf("90 vs 100 = %v", d)
	}
	d, ok = domain.Deviation(*isk(1), *isk(3)) // -66.666...: shown to 18 places, compared exactly
	if !ok || d.String() != "-66.666666666666666667" {
		t.Fatalf("1 vs 3 = %v", d)
	}
	if _, ok := domain.Deviation(*isk(90), *isk(0)); ok {
		t.Fatal("a zero average must have no deviation")
	}
}

func mustDec(t fataler, s string) domain.Decimal {
	t.Helper()
	d, err := domain.ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPercentageLimits(t *testing.T) {
	pct := func(s string, d domain.Direction, days uint32) error {
		p, err := domain.ParsePercent(s)
		if err != nil {
			return err
		}
		_, err = domain.PercentageThreshold(p, d, days)
		return err
	}
	for _, c := range []struct {
		pct  string
		d    domain.Direction
		days uint32
		ok   bool
	}{
		{"100", domain.Below, 7, true},
		{"101", domain.Below, 7, false}, // a price cannot fall more than 100 %
		{"10000", domain.Above, 7, true},
		{"10000.01", domain.Above, 7, false},
		{"0.001", domain.Above, 7, false}, // more than two decimals
		{"0.01", domain.Above, 7, true},
		{"0", domain.Above, 7, false},
		{"5", domain.Above, 0, false},
		{"5", domain.Above, 366, false},
		{"5", domain.Above, 365, true},
		{"1e2", domain.Above, 7, false},
		{"-5", domain.Above, 7, false},
	} {
		if err := pct(c.pct, c.d, c.days); (err == nil) != c.ok {
			t.Errorf("%s %v %dd: err=%v, want ok=%v", c.pct, c.d, c.days, err, c.ok)
		}
	}
	if _, err := domain.AbsoluteThreshold(*isk(0), domain.Above); err == nil {
		t.Error("a zero price threshold must be refused")
	}
}

func TestPhasesFollowTheCondition(t *testing.T) {
	a := alert(t, absolute(t, 100, domain.Above), true, 0, "10")
	if a.State().Phase != domain.Unknown {
		t.Fatal("a new alert has no evaluation yet")
	}
	a.Evaluate(isk(50), nil, 0)
	if a.State().Phase != domain.Armed {
		t.Fatalf("phase %v", a.State().Phase)
	}
	if got := a.Evaluate(isk(100), nil, 1); got != domain.Triggered {
		t.Fatalf("threshold is inclusive: %v", got)
	}
	if a.State().Phase != domain.Met {
		t.Fatalf("phase %v", a.State().Phase)
	}
	a.Evaluate(isk(95), nil, 2) // inside the 10 % margin: boundary is 90
	if a.State().Phase != domain.Waiting {
		t.Fatalf("phase %v", a.State().Phase)
	}
	if got := a.Evaluate(isk(100), nil, 3); got != domain.Unchanged || a.State().Phase != domain.Met {
		t.Fatalf("going back to met from waiting must not trigger: %v %v", got, a.State().Phase)
	}
	a.Evaluate(isk(89), nil, 4)
	if a.State().Phase != domain.Armed {
		t.Fatalf("strictly past the boundary re-arms: %v", a.State().Phase)
	}
	a.Evaluate(isk(90), nil, 5) // exactly on the boundary: not past it
}

func TestBelowAlertAndBoundaryAreInclusiveAndStrictRespectively(t *testing.T) {
	a := alert(t, absolute(t, 100, domain.Below), true, 0, "10")
	if got := a.Evaluate(isk(100), nil, 0); got != domain.Triggered {
		t.Fatalf("<= fires: %v", got)
	}
	a.Evaluate(isk(110), nil, 1) // boundary 110: equal is not strictly past
	if a.State().Phase != domain.Waiting {
		t.Fatalf("phase %v", a.State().Phase)
	}
	a.Evaluate(isk(111), nil, 2)
	if a.State().Phase != domain.Armed {
		t.Fatalf("phase %v", a.State().Phase)
	}
}

func TestCooldownSuppressesAndNeedsTheConditionToClear(t *testing.T) {
	a := alert(t, absolute(t, 100, domain.Above), true, 1_000, "0")
	if a.Evaluate(isk(100), nil, 0) != domain.Triggered {
		t.Fatal("first crossing triggers")
	}
	a.Evaluate(isk(50), nil, 100) // clears
	if got := a.Evaluate(isk(100), nil, 500); got != domain.Suppressed {
		t.Fatalf("a crossing inside the cooldown is suppressed: %v", got)
	}
	if a.State().LastTrigger == nil || *a.State().LastTrigger != 0 {
		t.Fatal("a suppressed crossing must not restart the cooldown")
	}
	// Cooldown over while the condition still holds: nothing is sent, the crossing was handled.
	if got := a.Evaluate(isk(100), nil, 5_000); got != domain.Unchanged {
		t.Fatalf("%v", got)
	}
	a.Evaluate(isk(50), nil, 5_001)
	if got := a.Evaluate(isk(100), nil, 6_000); got != domain.Triggered {
		t.Fatalf("after clearing and the cooldown: %v", got)
	}
}

func TestOneTimeAlertCompletesAndStopsEvaluating(t *testing.T) {
	a := alert(t, absolute(t, 100, domain.Above), false, 0, "0")
	if a.Evaluate(isk(100), nil, 0) != domain.Triggered || !a.State().Completed {
		t.Fatalf("one-time alert must complete with its first trigger: %+v", a.State())
	}
	a.Evaluate(isk(50), nil, 1)
	if got := a.Evaluate(isk(100), nil, 2); got != domain.Unchanged {
		t.Fatalf("a completed alert never fires again: %v", got)
	}
}

func TestMissingDataLeavesTheStateUntouched(t *testing.T) {
	a := alert(t, absolute(t, 100, domain.Above), true, 0, "0")
	if got := a.Evaluate(nil, nil, 0); got != domain.Unavailable || a.State().Phase != domain.Unknown {
		t.Fatalf("no price: %v %v", got, a.State().Phase)
	}
	p, _ := domain.ParsePercent("10")
	th, _ := domain.PercentageThreshold(p, domain.Above, 7)
	b := alert(t, th, true, 0, "0")
	if got := b.Evaluate(isk(200), nil, 0); got != domain.Unavailable {
		t.Fatalf("no baseline: %v", got)
	}
	if got := b.Evaluate(isk(200), isk(0), 0); got != domain.Unavailable {
		t.Fatalf("a zero baseline is not a baseline: %v", got)
	}
}

func TestPercentageAlertCrossesOnTheExactDeviation(t *testing.T) {
	p, _ := domain.ParsePercent("15")
	th, _ := domain.PercentageThreshold(p, domain.Below, 7)
	a := alert(t, th, true, 0, "0")
	if got := a.Evaluate(isk(8_501), isk(10_000), 0); got != domain.Unchanged {
		t.Fatalf("-14.99%% is not below -15%%: %v", got)
	}
	if got := a.Evaluate(isk(8_500), isk(10_000), 1); got != domain.Triggered {
		t.Fatalf("-15.00%% fires (inclusive): %v", got)
	}
}

func TestPercentageAboveFiresAtTheExactBoundaryWithHugePrices(t *testing.T) {
	p, _ := domain.ParsePercent("0.01")
	th, _ := domain.PercentageThreshold(p, domain.Above, 7)
	a := alert(t, th, true, 0, "0")
	base := int64(9_000_000_000_000_000_000)
	// base * 1.0001 is 9_000_900_000_000_000_000 exactly: beyond int64 intermediates for *10000.
	if got := a.Evaluate(isk(9_000_900_000_000_000_000-1), isk(base), 0); got != domain.Unchanged {
		t.Fatalf("one hundredth short: %v", got)
	}
	if got := a.Evaluate(isk(9_000_900_000_000_000_000), isk(base), 1); got != domain.Triggered {
		t.Fatalf("exactly at the threshold: %v", got)
	}
}

func TestRestoredStateContinuesWhereItStopped(t *testing.T) {
	th := absolute(t, 100, domain.Below)
	last := clock.Millis(0)
	a, err := domain.RestoreAlert(th, true, 1_000, mustDec(t, "0"), domain.State{Phase: domain.Armed, LastTrigger: &last})
	if err != nil {
		t.Fatal(err)
	}
	if got := a.Evaluate(isk(100), nil, 500); got != domain.Suppressed {
		t.Fatalf("%v", got)
	}
	b, _ := domain.RestoreAlert(th, true, 1_000, mustDec(t, "0"), a.State())
	if got := b.Evaluate(isk(90), nil, 5_000); got != domain.Unchanged {
		t.Fatalf("met stays met: %v", got)
	}
}

func TestHysteresisAboveOneHundredIsRefused(t *testing.T) {
	if _, err := domain.NewAlert(absolute(t, 100, domain.Above), true, 0, mustDec(t, "100.01")); err == nil {
		t.Fatal("hysteresis over 100 accepted")
	}
}

func TestDecimalParsingIsStrict(t *testing.T) {
	for _, bad := range []string{"", "1e3", "1/2", "-1", "+1", " 1", "1.", ".5", "0x10", "1,5"} {
		if _, err := domain.ParseDecimal(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"0", "10", "15.25", "0.5"} {
		if _, err := domain.ParseDecimal(good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
}

func TestRepeatedObservationTriggersAtMostOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		threshold := rapid.Int64Range(1, 1_000_000).Draw(t, "threshold")
		price := rapid.Int64Range(0, 2_000_000).Draw(t, "price")
		repeats := rapid.IntRange(1, 20).Draw(t, "repeats")
		above := rapid.Bool().Draw(t, "above")
		dir := domain.Below
		if above {
			dir = domain.Above
		}
		a := alert(t, absolute(t, threshold, dir), true, 0, "0")
		triggers := 0
		for n := 0; n < repeats; n++ {
			if a.Evaluate(isk(price), nil, clock.Millis(n)) == domain.Triggered {
				triggers++
			}
		}
		met := price <= threshold
		if above {
			met = price >= threshold
		}
		if want := map[bool]int{true: 1, false: 0}[met]; triggers != want {
			t.Fatalf("triggers=%d want %d", triggers, want)
		}
	})
}

func TestTriggersRespectCooldownAndRearming(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		prices := rapid.SliceOfN(rapid.Int64Range(0, 199), 1, 60).Draw(t, "prices")
		cooldown := uint64(rapid.IntRange(0, 9).Draw(t, "cooldown"))
		a := alert(t, absolute(t, 100, domain.Above), true, cooldown, "0")
		last := clock.Millis(-1 << 62)
		clearedSince := true
		for n, p := range prices {
			at := clock.Millis(n)
			if a.Evaluate(isk(p), nil, at) == domain.Triggered {
				if !clearedSince {
					t.Fatalf("triggered at %d without the condition clearing", n)
				}
				if int64(at-last) < int64(cooldown) {
					t.Fatalf("triggered %d ms after the last, cooldown %d", at-last, cooldown)
				}
				last = at
			}
			clearedSince = p < 100
		}
	})
}

func TestRoundedKeepsTwoDecimalsTiesToEvenAndNeverPrintsNegativeZero(t *testing.T) {
	price := func(h int64) money.Price { p, _ := money.NewPrice(h); return p }
	for _, c := range []struct {
		price, average int64
		want           string
	}{
		{125, 100, "25"},     // exact whole
		{4500, 4000, "12.5"}, // trailing zero dropped
		{101, 100, "1"},      // 1.00 -> 1
		{9999, 10000, "-0.01"},
		{1001, 1000, "0.1"},    // 0.1
		{10005, 10000, "0.05"}, // 0.05
		{1, 3, "-66.67"},       // rounds up from 66.666...
		{100_001, 100_000, "0"},
		{75, 100, "-25"},
	} {
		dev, ok := domain.Deviation(price(c.price), price(c.average))
		if !ok {
			t.Fatalf("%d/%d: no deviation", c.price, c.average)
		}
		if got := dev.Rounded(2); got != c.want {
			t.Errorf("deviation(%d,%d).Rounded(2) = %q, want %q", c.price, c.average, got, c.want)
		}
	}
	// A tie goes to the even digit: 0.125 -> 0.12, 0.135 -> 0.14.
	for text, want := range map[string]string{"0.125": "0.12", "0.135": "0.14", "0.005": "0", "0.015": "0.02"} {
		d, err := domain.ParseDecimal(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Rounded(2); got != want {
			t.Errorf("%s.Rounded(2) = %q, want %q", text, got, want)
		}
	}
}
