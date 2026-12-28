package money_test

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// Shared ISK cases from docs/superpowers/specs/2026-12-28-go-interfaces.md ("ISK acceptance cases").
func TestParsePriceAcceptanceCases(t *testing.T) {
	for text, want := range map[string]int64{
		"0.1":                  10,
		"0.10":                 10,
		"180000.50":            18_000_050,
		"180000":               18_000_000,
		"5.05":                 505,
		"92233720368547758.07": math.MaxInt64,
	} {
		got, err := money.ParsePrice(text)
		if err != nil || got.Hundredths() != want {
			t.Errorf("ParsePrice(%q) = %v, %v; want %d", text, got, err, want)
		}
	}
}

func TestParsePriceRejections(t *testing.T) {
	for text, want := range map[string]error{
		"":                     money.ErrEmpty,
		"-1":                   money.ErrNegative,
		"1.001":                money.ErrTooPrecise,
		"1e2":                  money.ErrInvalid,
		"1E2":                  money.ErrInvalid,
		"92233720368547758.08": money.ErrOverflow,
		"9223372036854775807":  money.ErrOverflow,
		" 5":                   money.ErrInvalid,
		"5.":                   money.ErrInvalid,
		".5":                   money.ErrInvalid,
		"+5":                   money.ErrInvalid,
		"1,000":                money.ErrInvalid,
		"1_000":                money.ErrInvalid,
		"0x10":                 money.ErrInvalid,
		"５":                    money.ErrInvalid, // full-width digit
		"1.0.0":                money.ErrInvalid,
	} {
		if _, err := money.ParsePrice(text); !errors.Is(err, want) {
			t.Errorf("ParsePrice(%q) error = %v; want %v", text, err, want)
		}
	}
}

func TestParseAmountIsSigned(t *testing.T) {
	for text, want := range map[string]int64{"-0.25": -25, "0.25": 25, "-1": -100, "-0": 0, "-92233720368547758.07": -math.MaxInt64} {
		got, err := money.ParseAmount(text)
		if err != nil || got.Hundredths() != want {
			t.Errorf("ParseAmount(%q) = %v, %v; want %d", text, got, err, want)
		}
	}
	for text, want := range map[string]error{"--1": money.ErrInvalid, "-": money.ErrInvalid, "-92233720368547758.08": money.ErrOverflow, "-1.001": money.ErrTooPrecise} {
		if _, err := money.ParseAmount(text); !errors.Is(err, want) {
			t.Errorf("ParseAmount(%q) error = %v; want %v", text, err, want)
		}
	}
}

func TestStringForms(t *testing.T) {
	if got := ma(-25).String(); got != "-0.25" {
		t.Errorf("got %q", got)
	}
	if got := mp(18_000_050).String(); got != "180000.50" {
		t.Errorf("got %q", got)
	}
	if got := mp(math.MaxInt64).String(); got != "92233720368547758.07" {
		t.Errorf("got %q", got)
	}
}

func TestCheckedArithmeticRejectsOverflowWithoutWrapping(t *testing.T) {
	max := mp(math.MaxInt64)
	if _, err := max.Add(mp(1)); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("Add overflow: %v", err)
	}
	if _, err := max.Total(2); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("Total overflow: %v", err)
	}
	if _, err := mp(1).Total(math.MaxUint64); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("Total quantity overflow: %v", err)
	}
	got, err := mp(3).Total(4)
	if err != nil || got.Hundredths() != 12 {
		t.Fatalf("Total = %v %v", got, err)
	}
	a := ma(-math.MaxInt64)
	if _, err := a.Add(ma(-1)); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("Amount.Add underflow: %v", err)
	}
	if _, err := money.NewAmount(math.MinInt64); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("MinInt64 must be rejected so negation is total: %v", err)
	}
	if _, err := money.NewPrice(-1); !errors.Is(err, money.ErrNegative) {
		t.Fatalf("NewPrice(-1): %v", err)
	}
}

func TestPriceDifferenceIsSignedAndNeverWraps(t *testing.T) {
	d := mp(100).Sub(mp(125))
	if d.Hundredths() != -25 {
		t.Fatalf("100-125 = %v", d)
	}
	if d := mp(0).Sub(mp(math.MaxInt64)); d.Hundredths() != -math.MaxInt64 {
		t.Fatalf("0-max = %v", d)
	}
}

func TestRoundingModes(t *testing.T) {
	type c struct {
		v          int64
		num, den   uint64
		mode       money.Rounding
		want       int64
		wantNegSym int64 // result for -v with the same mode
	}
	cases := []c{
		// 100.5 hundredths (1.005 ISK): half-up gives 101 (the install-cost case).
		{1005, 1, 10, money.HalfUp, 101, -100},
		{1005, 1, 10, money.Floor, 100, -101},
		{1005, 1, 10, money.Ceil, 101, -100},
		{1005, 1, 10, money.TowardZero, 100, -100},
		{4, 1, 10, money.HalfUp, 0, 0},
		{5, 1, 10, money.HalfUp, 1, 0}, // 0.5 -> 1 ; -0.5 -> 0 (ties toward +inf)
		{6, 1, 10, money.HalfUp, 1, -1},
		{7, 1, 3, money.Floor, 2, -3},
		{7, 1, 3, money.Ceil, 3, -2},
		{7, 1, 1, money.Floor, 7, -7},
	}
	for _, x := range cases {
		got, err := ma(x.v).MulDiv(x.num, x.den, x.mode)
		if err != nil || got.Hundredths() != x.want {
			t.Errorf("%d*%d/%d %v = %v,%v want %d", x.v, x.num, x.den, x.mode, got, err, x.want)
		}
		neg, err := ma(-x.v).MulDiv(x.num, x.den, x.mode)
		if err != nil || neg.Hundredths() != x.wantNegSym {
			t.Errorf("-%d*%d/%d %v = %v,%v want %d", x.v, x.num, x.den, x.mode, neg, err, x.wantNegSym)
		}
	}
	if _, err := ma(1).MulDiv(1, 0, money.Floor); !errors.Is(err, money.ErrInvalid) {
		t.Fatalf("zero denominator: %v", err)
	}
	// Intermediate exceeds 64 bits but result fits.
	big, err := mp(math.MaxInt64).MulDiv(math.MaxUint64, math.MaxUint64, money.Floor)
	if err != nil || big.Hundredths() != math.MaxInt64 {
		t.Fatalf("wide intermediate: %v %v", big, err)
	}
	// Result does not fit.
	if _, err := mp(math.MaxInt64).MulDiv(2, 1, money.Floor); !errors.Is(err, money.ErrOverflow) {
		t.Fatalf("overflow: %v", err)
	}
}

func TestLotFeeCumulativeFloor(t *testing.T) {
	// Three units at 1.00 each, lot fee 0.02: one-unit allocations cost 1.00, 1.01, 1.01.
	fee := money.NewSplit(mp(2), 3)
	unit := mp(100)
	var costs []string
	var used uint64
	for i := 0; i < 3; i++ {
		share, err := fee.Share(used, 1)
		if err != nil {
			t.Fatal(err)
		}
		used++
		c, err := unit.Add(share)
		if err != nil {
			t.Fatal(err)
		}
		costs = append(costs, c.String())
	}
	if costs[0] != "1.00" || costs[1] != "1.01" || costs[2] != "1.01" {
		t.Fatalf("costs = %v", costs)
	}
	all, err := fee.Share(0, 3)
	if err != nil || all.Hundredths() != 2 {
		t.Fatalf("single allocation share = %v, %v", all, err)
	}
	if _, err := fee.Share(2, 2); !errors.Is(err, money.ErrInvalid) {
		t.Fatalf("beyond the lot: %v", err)
	}
}

func TestRealizedResult(t *testing.T) {
	sale := mp(100)
	basis, fees := money.Known(mp(125)), money.Known(mp(0))
	r, err := money.Realize(sale, basis, fees)
	if err != nil || r.Status != money.Realized || r.Profit.Hundredths() != -25 {
		t.Fatalf("loss case: %+v %v", r, err)
	}
	r, _ = money.Realize(sale, money.Unknown[money.Price](), fees)
	if r.Status != money.UnresolvedBasis {
		t.Fatalf("missing basis: %+v", r)
	}
	r, _ = money.Realize(sale, basis, money.Unknown[money.Price]())
	if r.Status != money.UnresolvedFees {
		t.Fatalf("missing fees: %+v", r)
	}
	// Unknown is not zero: zero fees confirmed is a different input from fees never confirmed.
	r, _ = money.Realize(sale, basis, money.Known(mp(0)))
	if r.Status != money.Realized {
		t.Fatalf("confirmed zero fees: %+v", r)
	}
}

func TestWeightedBaseline(t *testing.T) {
	avg, ok, err := money.WeightedAverage([]money.Day{{Average: mp(1000), Volume: 1}, {Average: mp(2000), Volume: 3}})
	if err != nil || !ok || avg.String() != "17.50" {
		t.Fatalf("baseline = %v %v %v", avg, ok, err)
	}
	if _, ok, _ := money.WeightedAverage(nil); ok {
		t.Fatal("no data must give no baseline")
	}
	if _, ok, _ := money.WeightedAverage([]money.Day{{Average: mp(1000), Volume: 0}}); ok {
		t.Fatal("zero volume must give no baseline")
	}
	// half-up: (1 * 1.01 + 1 * 1.02)/2 = 1.015 -> 1.02
	avg, _, _ = money.WeightedAverage([]money.Day{{Average: mp(101), Volume: 1}, {Average: mp(102), Volume: 1}})
	if avg.Hundredths() != 102 {
		t.Fatalf("half-up: %v", avg)
	}
}

func TestBrowserSerialization(t *testing.T) {
	// The L02 browser wire carries ISK as integer hundredths in a JSON string.
	big := mp(math.MaxInt64)
	raw, err := json.Marshal(struct{ P money.Price }{big})
	if err != nil || string(raw) != `{"P":"9223372036854775807"}` {
		t.Fatalf("marshal = %s %v", raw, err)
	}
	var back struct{ P money.Price }
	if err := json.Unmarshal(raw, &back); err != nil || back.P != big {
		t.Fatalf("round trip = %v %v", back, err)
	}
	for _, bad := range []string{`{"P":1.5}`, `{"P":"1.5"}`, `{"P":"-1"}`, `{"P":"1e2"}`, `{"P":null}`, `{"P":true}`, `{"P":"9223372036854775808"}`, `{"P":9007199254740993}`, `{"P":""}`} {
		var x struct{ P money.Price }
		if err := json.Unmarshal([]byte(bad), &x); err == nil {
			t.Errorf("accepted %s -> %v", bad, x.P)
		}
	}
	// A JSON number within the browser's safe range is read exactly (internal payloads).
	var small struct{ P money.Price }
	if err := json.Unmarshal([]byte(`{"P":1234}`), &small); err != nil || small.P.Hundredths() != 1234 {
		t.Fatalf("small number: %v %v", small, err)
	}
	var signed struct{ A money.Amount }
	if err := json.Unmarshal([]byte(`{"A":"-25"}`), &signed); err != nil || signed.A.Hundredths() != -25 {
		t.Fatalf("signed: %v %v", signed, err)
	}
}

// Negative control: a float64 money path cannot represent these values. The test proves the
// property the integer path has and the wrong answer does not.
func TestNegativeControlFloatMoneyIsWrong(t *testing.T) {
	const hundredths = int64(9007199254740993) // 2^53+1
	if int64(float64(hundredths)) == hundredths {
		t.Fatal("float64 unexpectedly exact; the negative control is void")
	}
	p := mp(hundredths)
	if p.Hundredths() != hundredths {
		t.Fatal("integer path lost precision")
	}
	// 0.1 + 0.2 style error: ten additions of 0.10 ISK in float differ from 1.00.
	f := 0.0
	for i := 0; i < 10; i++ {
		f += 0.1
	}
	if f == 1.0 {
		t.Fatal("float sum exact; control void")
	}
	sum := mp(0)
	for i := 0; i < 10; i++ {
		sum, _ = sum.Add(mp(10))
	}
	if sum.Hundredths() != 100 {
		t.Fatalf("integer sum = %v", sum)
	}
}

func priceGen() *rapid.Generator[money.Price] {
	return rapid.Custom(func(t *rapid.T) money.Price {
		return mp(rapid.Int64Range(0, math.MaxInt64).Draw(t, "hundredths"))
	})
}

func TestPropertyTextRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := priceGen().Draw(t, "p")
		back, err := money.ParsePrice(p.String())
		if err != nil || back != p {
			t.Fatalf("%v -> %q -> %v, %v", p, p.String(), back, err)
		}
	})
}

func TestPropertyJSONRoundTripAboveSafeInteger(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.Int64Range(1<<53, math.MaxInt64).Draw(t, "p")
		raw, err := json.Marshal(mp(p))
		if err != nil {
			t.Fatal(err)
		}
		var back money.Price
		if err := json.Unmarshal(raw, &back); err != nil || back.Hundredths() != p {
			t.Fatalf("%s -> %v %v", raw, back, err)
		}
	})
}

func TestPropertySplitAndRecombineCostsAddUp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		fee := mp(rapid.Int64Range(0, 1<<40).Draw(t, "fee"))
		qty := rapid.Uint64Range(1, 1000).Draw(t, "qty")
		split := money.NewSplit(fee, qty)
		// Any partition of the lot into consecutive takes sums to the whole fee.
		var used uint64
		var sum money.Price
		for used < qty {
			take := rapid.Uint64Range(1, qty-used).Draw(t, "take")
			share, err := split.Share(used, take)
			if err != nil {
				t.Fatal(err)
			}
			sum, err = sum.Add(share)
			if err != nil {
				t.Fatal(err)
			}
			used += take
		}
		if sum != fee {
			t.Fatalf("parts %v != whole %v", sum, fee)
		}
	})
}

func TestPropertyReplayInvariance(t *testing.T) {
	// The same inputs in any evaluation order give the same total (no hidden state).
	rapid.Check(t, func(t *rapid.T) {
		xs := rapid.SliceOfN(rapid.Int64Range(0, 1<<40), 0, 50).Draw(t, "xs")
		fwd, rev := mp(0), mp(0)
		for _, x := range xs {
			fwd, _ = fwd.Add(mp(x))
		}
		for i := len(xs) - 1; i >= 0; i-- {
			rev, _ = rev.Add(mp(xs[i]))
		}
		if fwd != rev {
			t.Fatalf("%v != %v", fwd, rev)
		}
	})
}

func TestPropertyRoundingBoundaries(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		v := rapid.Int64Range(-1<<50, 1<<50).Draw(t, "v")
		num := rapid.Uint64Range(0, 1<<20).Draw(t, "num")
		den := rapid.Uint64Range(1, 1<<20).Draw(t, "den")
		a := ma(v)
		fl, e1 := a.MulDiv(num, den, money.Floor)
		ce, e2 := a.MulDiv(num, den, money.Ceil)
		hu, e3 := a.MulDiv(num, den, money.HalfUp)
		tz, e4 := a.MulDiv(num, den, money.TowardZero)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			t.Fatal(e1, e2, e3, e4)
		}
		if fl.Hundredths() > ce.Hundredths() || ce.Hundredths()-fl.Hundredths() > 1 {
			t.Fatalf("floor %v ceil %v", fl, ce)
		}
		if hu != fl && hu != ce {
			t.Fatalf("half-up %v not adjacent: %v %v", hu, fl, ce)
		}
		if tz != fl && tz != ce {
			t.Fatalf("toward zero %v not adjacent", tz)
		}
		// Exactness: when the division is exact all modes agree.
		if (int64(num)*v)%int64(den) == 0 && !(fl == ce && ce == hu && hu == tz) {
			t.Fatalf("exact division differs: %v %v %v %v", fl, ce, hu, tz)
		}
	})
}

func TestPropertyWideProductsMatchBigInt(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := priceGen().Draw(t, "p")
		n := rapid.Uint64Range(0, math.MaxUint64).Draw(t, "n")
		d := rapid.Uint64Range(1, math.MaxUint64).Draw(t, "d")
		got, err := p.MulDiv(n, d, money.Floor)
		want, fits := referenceMulDivFloor(p.Hundredths(), n, d)
		if fits != (err == nil) || (fits && got.Hundredths() != want) {
			t.Fatalf("%v*%d/%d = %v,%v ; reference %d fits=%v", p, n, d, got, err, want, fits)
		}
	})
}

// referenceMulDivFloor is an independent big-integer oracle for p*n/d.
func referenceMulDivFloor(p int64, n, d uint64) (int64, bool) {
	r := new(big.Int).Mul(big.NewInt(p), new(big.Int).SetUint64(n))
	r.Quo(r, new(big.Int).SetUint64(d)) // operands are non-negative: Quo is floor
	if !r.IsInt64() {
		return 0, false
	}
	return r.Int64(), true
}

func mp(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

func ma(h int64) money.Amount {
	a, err := money.NewAmount(h)
	if err != nil {
		panic(err)
	}
	return a
}
