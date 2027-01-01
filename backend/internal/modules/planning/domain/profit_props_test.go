package domain_test

import (
	"math/big"
	"sort"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func freshQuote(bids, asks []market.DepthLevel) market.DepthQuote {
	return market.DepthQuote{State: market.Quoted, Freshness: market.Freshness{Kind: market.Fresh}, Bids: bids, Asks: asks}
}

func drawBids(t *rapid.T) []market.DepthLevel {
	prices := rapid.SliceOfN(rapid.Int64Range(1, 1_000_000), 1, 8).Draw(t, "prices")
	sort.Slice(prices, func(i, j int) bool { return prices[i] > prices[j] })
	out := make([]market.DepthLevel, len(prices))
	for i, p := range prices {
		out[i] = market.DepthLevel{Price: price(t, p), Volume: rapid.Uint64Range(1, 500).Draw(t, "volume")}
	}
	return out
}

// The bid walk equals an independent big-integer walk: highest first, exact, and it never prices a
// unit the ladder does not bid for.
func TestTheBidWalkMatchesAnExactReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bids := drawBids(t)
		units := rapid.Uint64Range(1, 4000).Draw(t, "units")
		got := domain.SellBids(freshQuote(bids, nil), units)

		want, left := new(big.Int), units
		for _, l := range bids {
			take := min(l.Volume, left)
			want.Add(want, new(big.Int).Mul(big.NewInt(l.Price.Hundredths()), new(big.Int).SetUint64(take)))
			left -= take
		}
		total, ok := got.Priced()
		if !ok || total.Hundredths() != want.Int64() || got.Unpriced() != left {
			t.Fatalf("got %v %v unpriced %d, want %s unpriced %d", total, ok, got.Unpriced(), want, left)
		}
		if (left == 0) != (got.State() == domain.Complete) {
			t.Fatalf("state %s with %d unpriced", got.State(), left)
		}
	})
}

// A fee is the exact share rounded up: never below the exact value, never a hundredth above it.
func TestFeeIsTheExactShareRoundedUp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		gross := rapid.Int64Range(0, 1<<62).Draw(t, "gross")
		bp := rapid.Uint64Range(0, 10_000).Draw(t, "bp")
		got, err := domain.FeeBP(price(t, gross), bp)
		if err != nil {
			t.Fatal(err)
		}
		exact := new(big.Int).Mul(big.NewInt(gross), new(big.Int).SetUint64(bp))
		scaled := new(big.Int).Mul(big.NewInt(got.Hundredths()), big.NewInt(10_000))
		if scaled.Cmp(exact) < 0 || new(big.Int).Sub(scaled, exact).Cmp(big.NewInt(10_000)) >= 0 {
			t.Fatalf("fee %s of %d at %d bp is not the exact share rounded up", got, gross, bp)
		}
	})
}

// With huge prices and volumes a figure is exact or too_large. It never wraps, and what a complete
// sale reports equals the big-integer arithmetic.
func TestASaleIsExactOrTooLargeNeverWrapped(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.Int64Range(1, 1<<62).Draw(t, "price")
		vol := rapid.Uint64Range(1, 16).Draw(t, "volume")
		units := rapid.Uint64Range(1, 16).Draw(t, "units")
		bp := rapid.Uint64Range(0, 10_000).Draw(t, "bp")
		rate := rapid.Int64Range(0, 1<<60).Draw(t, "rate")
		vm := rapid.Uint64Range(0, 1<<40).Draw(t, "unit volume")
		s := domain.Sell(domain.SaleInput{
			Basis: domain.SaleInstant, Quote: freshQuote([]market.DepthLevel{{Price: price(t, p), Volume: vol}}, nil), Units: units,
			SalesTaxBP: money.Known(bp), Hauling: domain.Hauling{UnitVolumeMicro: vm, VolumeKnown: true, Rate: money.Known(price(t, rate))},
		})
		net, ok := s.Net.Amount()
		if !ok {
			if s.Net.State() == domain.Complete {
				t.Fatal("complete without an amount")
			}
			return
		}
		sold := min(units, vol)
		gross := new(big.Int).Mul(big.NewInt(p), new(big.Int).SetUint64(sold))
		fee := new(big.Int).Mul(gross, new(big.Int).SetUint64(bp))
		fee.Add(fee, big.NewInt(9_999)).Quo(fee, big.NewInt(10_000))
		perUnit := new(big.Int).Mul(big.NewInt(rate), new(big.Int).SetUint64(vm))
		perUnit.Add(perUnit, big.NewInt(999_999)).Quo(perUnit, big.NewInt(1_000_000))
		haul := perUnit.Mul(perUnit, new(big.Int).SetUint64(sold))
		want := gross.Sub(gross, fee)
		want.Sub(want, haul)
		if s.Net.State() == domain.Complete && units > vol {
			t.Fatal("a short ladder is never complete")
		}
		if s.Net.State() == domain.Complete && want.Cmp(big.NewInt(net.Hundredths())) != 0 {
			t.Fatalf("net %s, want %s", net, want)
		}
	})
}

// Instant sale pays one fee, rounded up once, so net is monotone in the price: a better ladder
// never lowers it (a rate is at most 100 %, so a fee never grows faster than the gross).
func TestInstantNetIsMonotoneInTheSalePrice(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bids := drawBids(t)
		delta := rapid.Int64Range(0, 1000).Draw(t, "delta")
		better := make([]market.DepthLevel, len(bids))
		for i, l := range bids {
			better[i] = market.DepthLevel{Price: price(t, l.Price.Hundredths()+delta), Volume: l.Volume}
		}
		in := domain.SaleInput{Basis: domain.SaleInstant, Units: rapid.Uint64Range(1, 1000).Draw(t, "units"),
			SalesTaxBP: money.Known(rapid.Uint64Range(0, 10_000).Draw(t, "tax"))}
		in.Quote = freshQuote(bids, nil)
		lo := domain.Sell(in).Net
		in.Quote = freshQuote(better, nil)
		hi := domain.Sell(in).Net
		a, ok1 := lo.Priced()
		b, ok2 := hi.Priced()
		if !ok1 || !ok2 || b.Hundredths() < a.Hundredths() {
			t.Fatalf("net fell from %s to %s when the price rose by %d", a, b, delta)
		}
	})
}

func listedNet(t failer, ask int64, units uint64, taxBP, brokerBP uint64) int64 {
	t.Helper()
	s := domain.Sell(domain.SaleInput{Basis: domain.SaleListed, Units: units, SalesTaxBP: money.Known(taxBP), BrokerFeeBP: money.Known(brokerBP),
		Quote: freshQuote(nil, []market.DepthLevel{{Price: price(t, ask), Volume: 1}})})
	n, ok := s.Net.Amount()
	if !ok {
		t.Fatalf("listed net is not complete: %v", s.Net.State())
	}
	return n.Hundredths()
}

// The listed basis pays two fees, sales tax and broker fee, each rounded up on its own (each is a
// separate charge and neither may be understated). Two ceilings mean a higher ask can cost one
// hundredth more in rounding than it earns, so net is NOT exactly monotone: the bound is that a
// higher ask never lowers the net by more than 1 hundredth, when the two rates together are at
// most 100 %. With one of the two rates at zero it is exactly monotone.
func TestListedNetNeverFallsByMoreThanOneHundredth(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ask := rapid.Int64Range(1, 1_000_000).Draw(t, "ask")
		delta := rapid.Int64Range(0, 1000).Draw(t, "delta")
		units := rapid.Uint64Range(1, 1000).Draw(t, "units")
		tax := rapid.Uint64Range(0, 10_000).Draw(t, "tax")
		broker := rapid.Uint64Range(0, 10_000-tax).Draw(t, "broker")
		lo, hi := listedNet(t, ask, units, tax, broker), listedNet(t, ask+delta, units, tax, broker)
		floor := lo - 1
		if tax == 0 || broker == 0 {
			floor = lo
		}
		if hi < floor {
			t.Fatalf("listed net fell from %d to %d when the ask rose by %d (tax %d bp, broker %d bp, %d units)", lo, hi, delta, tax, broker, units)
		}
	})
}

// The counterexample rapid found (seed 11203071722578576073): at 1203 bp tax and 787 bp broker fee
// a one unit ask of 1424.52 nets 1141.04 and 1424.53 nets 1141.03. Each fee rounds up on its own,
// so the drop of one hundredth is the documented bound, not a defect.
func TestListedNetCanFallOneHundredthAtTheRoundingEdge(t *testing.T) {
	if lo, hi := listedNet(t, 142_452, 1, 1203, 787), listedNet(t, 142_453, 1, 1203, 787); lo != 114_104 || hi != 114_103 {
		t.Fatalf("got %d then %d, want 114104 then 114103", lo, hi)
	}
}

// The derived figures equal the big-integer floor of the exact ratio, or are too_large.
func TestFiguresMatchAnExactReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.Int64Range(-(1<<62), 1<<62).Draw(t, "profit")
		c := rapid.Int64Range(0, 1<<62).Draw(t, "invested")
		tsec := rapid.Uint64Range(1, 1<<40).Draw(t, "seconds")
		v := rapid.Uint64Range(1, 1<<40).Draw(t, "volume")
		f := domain.ComputeFigures(amount(t, p), price(t, c), money.Known(tsec), money.Known(v))
		check := func(name string, m domain.Metric, num int64, den *big.Int) {
			n := new(big.Int).Mul(big.NewInt(p), big.NewInt(num))
			q, r := new(big.Int).DivMod(n, den, new(big.Int)) // Euclidean: floor for a positive divisor
			_ = r
			got, ok := m.Value()
			if !q.IsInt64() {
				if ok || m.Reason() != domain.ReasonTooLarge {
					t.Fatalf("%s: %d does not fit and must be too_large", name, q)
				}
				return
			}
			if !ok || got != q.Int64() {
				t.Fatalf("%s: got %d (%v), want %s", name, got, ok, q)
			}
		}
		check("per hour", f.PerHour, 3600, new(big.Int).SetUint64(tsec))
		check("per m3", f.PerM3, 1_000_000, new(big.Int).SetUint64(v))
		if c > 0 {
			check("margin", f.MarginBP, 10_000, big.NewInt(c))
		}
	})
}

func drawRow(t *rapid.T, product id.Type) domain.Row {
	amt := amount(t, rapid.Int64Range(-1_000_000, 1_000_000).Draw(t, "profit"))
	fresh := rapid.Bool().Draw(t, "fresh")
	var s domain.Signed
	switch rapid.IntRange(0, 2).Draw(t, "state") {
	case 0:
		s = domain.CompleteSigned(amt, fresh)
	case 1:
		s = domain.PartialSigned(amt, fresh, domain.ReasonBatchNotAbsorbed)
	default:
		s = domain.UnknownSigned(domain.ReasonNoPrice)
	}
	job := money.Unknown[uint64]()
	if rapid.Bool().Draw(t, "has job") {
		job = money.Known(rapid.Uint64Range(1, 100_000).Draw(t, "job"))
	}
	return domain.NewRow(product, rapid.Bool().Draw(t, "waiting"), s, price(t, rapid.Int64Range(0, 1_000_000).Draw(t, "invested")),
		job, money.Known(rapid.Uint64Range(1, 1_000_000).Draw(t, "vol")))
}

// A ranked row is complete, fresh, profitable and has the figure of the objective; an unknown,
// partial, stale or waiting row never ranks; the order does not depend on the order of the input.
func TestRankingGatesAndOrderIndependence(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(0, 12).Draw(t, "n")
		rows := make([]domain.Row, n)
		for i := range rows {
			rows[i] = drawRow(t, id.Type(i+1))
		}
		obj := rapid.SampledFrom([]domain.Objective{domain.ObjectiveProfitPerHour, domain.ObjectiveMargin,
			domain.ObjectiveProfitPerM3, domain.ObjectiveBatchProfit}).Draw(t, "objective")
		pol := domain.RankPolicy{Objective: obj}
		got, err := domain.RankRows(rows, pol)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Ranked)+len(got.Unranked) != n {
			t.Fatalf("%d rows in, %d out: nothing may be dropped", n, len(got.Ranked)+len(got.Unranked))
		}
		byProduct := map[id.Type]domain.Row{}
		for _, r := range rows {
			byProduct[r.Product] = r
		}
		for i, p := range got.Ranked {
			r := byProduct[p.Product]
			if a, ok := r.Profit.Amount(); r.Waiting || !ok || !r.Profit.Fresh() || a.Hundredths() <= 0 {
				t.Fatalf("row %+v ranked", r)
			}
			if i > 0 {
				q := got.Ranked[i-1]
				if q.Key < p.Key || (q.Key == p.Key && (q.BatchProfit.Hundredths() < p.BatchProfit.Hundredths() ||
					(q.BatchProfit.Hundredths() == p.BatchProfit.Hundredths() && q.Product >= p.Product))) {
					t.Fatalf("not in total order: %+v before %+v", q, p)
				}
			}
		}
		for _, p := range got.Unranked {
			if p.Ranked() || p.Group == "" {
				t.Fatalf("unranked row in group %q", p.Group)
			}
		}
		shuffled := append([]domain.Row(nil), rows...)
		for i := len(shuffled) - 1; i > 0; i-- {
			j := rapid.IntRange(0, i).Draw(t, "swap")
			shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
		}
		again, err := domain.RankRows(shuffled, pol)
		if err != nil {
			t.Fatal(err)
		}
		if !samePlacements(got.Ranked, again.Ranked) || !samePlacements(got.Unranked, again.Unranked) {
			t.Fatalf("the ranking depends on the order of the input:\n%+v\n%+v", got, again)
		}
	})
}

func samePlacements(a, b []domain.Placement) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Product != b[i].Product || a[i].Group != b[i].Group || a[i].Key != b[i].Key {
			return false
		}
	}
	return true
}

// The return rule equals exact arithmetic: now x 2 >= dismissed x 3 on big integers.
func TestDismissalReturnRuleMatchesExactArithmetic(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		d := rapid.Int64Range(1, 1<<62).Draw(t, "dismissed")
		n := rapid.Int64Range(-5, 1<<62).Draw(t, "now")
		got := domain.DismissalEnds(domain.Dismissal{Fingerprint: "x", Known: true, Figure: d}, domain.Current{Fingerprint: "x", Ranked: true, Figure: n})
		want := new(big.Int).Mul(big.NewInt(n), big.NewInt(2)).Cmp(new(big.Int).Mul(big.NewInt(d), big.NewInt(3))) >= 0
		if got != want {
			t.Fatalf("dismissed %d now %d: got %v, want %v", d, n, got, want)
		}
	})
}
