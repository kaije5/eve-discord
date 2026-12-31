package domain_test

import (
	"math/big"
	"sort"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func drawLadder(t *rapid.T) []market.DepthLevel {
	prices := rapid.SliceOfN(rapid.Int64Range(1, 1_000_000), 1, 8).Draw(t, "prices")
	sort.Slice(prices, func(i, j int) bool { return prices[i] < prices[j] })
	out := make([]market.DepthLevel, len(prices))
	for i, p := range prices {
		out[i] = market.DepthLevel{Price: price(t, p), Volume: rapid.Uint64Range(1, 500).Draw(t, "volume")}
	}
	return out
}

// The walk equals an independent big-integer walk: cheapest first, exact, and it never prices a
// unit the ladder does not offer.
func TestTheLadderWalkMatchesAnExactReference(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		asks := drawLadder(t)
		units := rapid.Uint64Range(1, 4000).Draw(t, "units")
		got := domain.PriceAsks(market.DepthQuote{State: market.Quoted, Freshness: market.Freshness{Kind: market.Fresh}, Asks: asks}, units)

		want, left := new(big.Int), units
		for _, l := range asks {
			take := l.Volume
			if take > left {
				take = left
			}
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

func drawFigure(t *rapid.T) domain.Figure {
	total := price(t, rapid.Int64Range(0, 1_000_000).Draw(t, "total"))
	fresh := rapid.Bool().Draw(t, "fresh")
	switch rapid.IntRange(0, 2).Draw(t, "state") {
	case 0:
		return domain.CompleteFigure(total, fresh)
	case 1:
		return domain.PartialFigure(total, rapid.Uint64Range(1, 9).Draw(t, "unpriced"), fresh, domain.ReasonLadderTooShort)
	}
	return domain.UnknownFigure(domain.ReasonNoPrice)
}

// Adding figures in any order gives the same result, and a sum with an unknown part is unknown,
// never a smaller number.
func TestSumIsOrderIndependentAndNeverTurnsUnknownIntoANumber(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		parts := rapid.SliceOfN(rapid.Custom(drawFigure), 0, 8).Draw(t, "parts")
		a := domain.Sum(parts...)
		b := domain.Sum(rapid.Permutation(parts).Draw(t, "perm")...)
		ta, oka := a.Priced()
		tb, okb := b.Priced()
		if a.State() != b.State() || oka != okb || ta != tb || a.Fresh() != b.Fresh() {
			t.Fatalf("%+v differs from %+v", a, b)
		}
		anyUnknown, anyPartial := false, false
		for _, p := range parts {
			anyUnknown = anyUnknown || p.State() == domain.Unknown
			anyPartial = anyPartial || p.State() == domain.Partial
		}
		switch {
		case anyUnknown && (a.State() != domain.Unknown || oka):
			t.Fatalf("a sum with an unknown part is %s", a.State())
		case !anyUnknown && anyPartial && a.State() != domain.Partial:
			t.Fatalf("a sum with a partial part is %s", a.State())
		case !anyUnknown && !anyPartial && a.State() != domain.Complete:
			t.Fatalf("a sum of complete parts is %s", a.State())
		}
	})
}

// The cheaper marker is never set on an incomplete or stale figure, and when it is set it agrees
// with the totals: build only when strictly below every usable hub, buy otherwise.
func TestTheCheaperMarkIsOnlyEverSetOnCompleteFreshFigures(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		build := drawFigure(t)
		var hubs []domain.HubOffer
		for i, f := range rapid.SliceOfN(rapid.Custom(drawFigure), 0, 5).Draw(t, "hubs") {
			hubs = append(hubs, domain.HubOffer{Hub: uint64(i + 1), Buy: f})
		}
		v := domain.Compare(build, hubs)
		usable := func(f domain.Figure) bool { _, ok := f.Total(); return ok && f.Fresh() }
		var best *money.Price
		for _, h := range hubs {
			if tot, _ := h.Buy.Total(); usable(h.Buy) && (best == nil || tot.Hundredths() < best.Hundredths()) {
				best = &tot
			}
		}
		if v.Mark == domain.MarkNone {
			if usable(build) && best != nil {
				t.Fatalf("both sides are usable but nothing was marked")
			}
			return
		}
		bt, _ := build.Total()
		if !usable(build) || best == nil {
			t.Fatalf("marked %q on figures that cannot be ranked", v.Mark)
		}
		if (v.Mark == domain.MarkBuild) != (bt.Hundredths() < best.Hundredths()) {
			t.Fatalf("mark %q with build %s and best hub %s", v.Mark, bt, best)
		}
		for _, b := range v.Blocks {
			if b.Side == domain.SideBuild {
				t.Fatalf("the build side is blocked yet marked: %+v", b)
			}
		}
	})
}

// The cost of hauling is never under-reported: it is at least the exact rational cost.
func TestHaulingIsRoundedUpNeverDown(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		vol := rapid.Uint64Range(1, 10_000_000).Draw(t, "volume")
		rate := rapid.Int64Range(0, 10_000_000).Draw(t, "rate")
		units := rapid.Uint64Range(1, 1000).Draw(t, "units")
		got, counted, err := domain.Hauling{UnitVolumeMicro: vol, VolumeKnown: true, Rate: money.Known(price(t, rate))}.Cost(units)
		if err != nil || !counted {
			t.Fatal(err, counted)
		}
		// per unit: ceil(rate * vol / 1e6), then times units
		per := new(big.Int).Mul(big.NewInt(rate), new(big.Int).SetUint64(vol))
		per.Add(per, big.NewInt(999_999)).Quo(per, big.NewInt(1_000_000))
		want := per.Mul(per, new(big.Int).SetUint64(units))
		exact := new(big.Int).Mul(big.NewInt(rate), new(big.Int).SetUint64(vol*units))
		if got.Hundredths() != want.Int64() || new(big.Int).Mul(big.NewInt(got.Hundredths()), big.NewInt(1_000_000)).Cmp(exact) < 0 {
			t.Fatalf("hauling %s, want %s and at least the exact cost", got, want)
		}
	})
}
