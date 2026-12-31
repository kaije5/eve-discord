package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func p(t *testing.T, h int64) money.Price {
	t.Helper()
	v, err := money.NewPrice(h)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func fresh() market.Freshness { return market.Freshness{Kind: market.Fresh} }

// ladder is a quoted book: asks cheapest first, bids highest first, as the market module gives it.
func (r *treeRig) ladder(t *testing.T, hub uint64, typ id.Type, fr market.Freshness, asks, bids []market.DepthLevel) {
	t.Helper()
	r.hubs.mu.Lock()
	defer r.hubs.mu.Unlock()
	r.hubs.quotes[[2]uint64{hub, uint64(typ)}] = market.DepthQuote{State: market.Quoted, Freshness: fr, Asks: asks, Bids: bids}
}

func lv(t *testing.T, price int64, vol uint64) market.DepthLevel {
	return market.DepthLevel{Price: p(t, price), Volume: vol}
}

type installs struct {
	cost money.Opt[money.Price]
	secs money.Opt[uint64]
	down error
	// stale says industry's cost data is older than its limit.
	stale bool
}

func (i installs) Install(context.Context, actor.Actor, application.InstallJob) (application.InstallQuote, error) {
	if i.down != nil {
		return application.InstallQuote{}, i.down
	}
	if _, ok := i.cost.Get(); !ok {
		return application.InstallQuote{Reasons: []domain.Reason{domain.ReasonNoCostIndex}}, nil
	}
	return application.InstallQuote{Cost: i.cost, Seconds: i.secs, Stale: i.stale}, nil
}

func pricedRig(t *testing.T, in application.Installs) *treeRig {
	t.Helper()
	r := setupTrees(t)
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Installs = in })
	r.twoHubs()
	// Prices in hundredths of ISK. The cheapest hub differs per part.
	r.ladder(t, hubA, mineral, fresh(), []market.DepthLevel{lv(t, 500, 100)}, []market.DepthLevel{lv(t, 400, 100)})
	r.ladder(t, hubB, mineral, fresh(), []market.DepthLevel{lv(t, 600, 100)}, nil)
	r.ladder(t, hubA, shared, fresh(), []market.DepthLevel{lv(t, 1_000, 100)}, nil)
	r.ladder(t, hubB, shared, fresh(), []market.DepthLevel{lv(t, 1_200, 100)}, nil)
	r.ladder(t, hubA, extra, fresh(), []market.DepthLevel{lv(t, 10_000, 100)}, nil)
	r.ladder(t, hubB, extra, fresh(), []market.DepthLevel{lv(t, 9_000, 100)}, nil)
	return r
}

func TestACompleteFreshBuildFigureIsComparedWithEveryHub(t *testing.T) {
	r := pricedRig(t, installs{cost: money.Known(p(t, 100_000)), secs: money.Known(uint64(1_200))})
	ctx := context.Background()
	// Buying two components at either hub costs more than building them.
	r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 10)}, nil)
	r.ladder(t, hubB, component, fresh(), []market.DepthLevel{lv(t, 90_000, 10)}, nil)
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	c := nodeOf(t, v, component)

	// 10 minerals at hub A (5.00), 8 of the shared part at hub A (10.00), 2 extras at hub B (90.00),
	// and the install cost: the cheapest hub is chosen per part.
	want := int64(10*500 + 8*1_000 + 2*9_000 + 100_000)
	total, ok := c.Build.Total()
	if !ok || total.Hundredths() != want || !c.Build.Fresh() {
		t.Fatalf("component build figure %v %v, want %d", total, ok, want)
	}
	if len(c.Offers) != 2 || c.Offers[0].Hub != hubA || c.Offers[1].Hub != hubB {
		t.Fatalf("one offer per hub in the order of the settings: %+v", c.Offers)
	}
	if got, _ := c.Offers[0].Buy.Total(); got.Hundredths() != 160_000 {
		t.Fatalf("two components at hub A: %v", got)
	}
	if c.Verdict.Mark != domain.MarkBuild || c.Verdict.Hub != hubA {
		t.Fatalf("building is cheaper: %+v", c.Verdict)
	}
	if c.Seconds == nil || *c.Seconds != 1_200 {
		t.Fatalf("the job time is shown beside the cost, not turned into ISK: %v", c.Seconds)
	}
}

func TestOwnedStockIsValuedAtTheBidNotTakenAsFree(t *testing.T) {
	r := pricedRig(t, installs{cost: money.Known(p(t, 100_000))})
	ctx := context.Background()
	// 4 of the 10 minerals the component needs are already at the build location. They are worth
	// the best bid at the valuation hub (4.00); the other 6 are bought at hub A (5.00).
	r.groups.set(mineral, groupAt(home, mineral, 4))
	r.inv.set(mineral, 4)
	r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 10)}, nil)
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	total, ok := nodeOf(t, v, component).Build.Total()
	want := int64(4*400 + 6*500 + 8*1_000 + 2*9_000 + 100_000)
	if !ok || total.Hundredths() != want {
		t.Fatalf("got %v %v, want %d", total, ok, want)
	}
}

func TestAnUnknownPartialOrStaleSideIsNeverRankedAndNeverZero(t *testing.T) {
	ctx := context.Background()
	t.Run("no install cost", func(t *testing.T) {
		r := pricedRig(t, nil) // no facility profile is known to planning
		r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 10)}, nil)
		c := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), component)
		if c.Build.State() != domain.Unknown || c.Verdict.Mark != domain.MarkNone {
			t.Fatalf("unknown build must not be ranked: %v %+v", c.Build.State(), c.Verdict)
		}
		if !containsReason(c.Build.Reasons(), domain.ReasonNoFacilityProfile) {
			t.Fatalf("reasons: %v", c.Build.Reasons())
		}
		if len(c.Verdict.Blocks) == 0 || c.Verdict.Blocks[0].Side != domain.SideBuild {
			t.Fatalf("the page says which side blocks: %+v", c.Verdict.Blocks)
		}
	})
	t.Run("a cost index that is missing says so", func(t *testing.T) {
		r := pricedRig(t, installs{})
		c := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), component)
		if c.Build.State() != domain.Unknown || !containsReason(c.Build.Reasons(), domain.ReasonNoCostIndex) {
			t.Fatalf("%v %v", c.Build.State(), c.Build.Reasons())
		}
	})
	t.Run("a ladder shorter than the quantity is partial", func(t *testing.T) {
		r := pricedRig(t, installs{cost: money.Known(p(t, 100_000))})
		r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 1)}, nil)
		c := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), component)
		o := c.Offers[0]
		if o.Buy.State() != domain.Partial || o.Buy.Unpriced() != 1 || o.UnitsOffered != 1 {
			t.Fatalf("partial offer: %v unpriced %d offered %d", o.Buy.State(), o.Buy.Unpriced(), o.UnitsOffered)
		}
	})
	t.Run("a stale price is shown and blocks the mark", func(t *testing.T) {
		r := pricedRig(t, installs{cost: money.Known(p(t, 100_000))})
		stale := market.Freshness{Kind: market.Stale, Age: 40 * time.Minute}
		r.ladder(t, hubA, component, stale, []market.DepthLevel{lv(t, 80_000, 10)}, nil)
		c := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), component)
		if c.Verdict.Mark != domain.MarkNone || c.Offers[0].Freshness.Kind != market.Stale {
			t.Fatalf("stale: %+v %+v", c.Verdict, c.Offers[0].Freshness)
		}
	})
	t.Run("an install cost from stale cost data is shown and blocks the mark", func(t *testing.T) {
		r := pricedRig(t, installs{cost: money.Known(p(t, 100_000)), stale: true})
		r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 10)}, nil)
		c := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), component)
		if total, ok := c.Build.Total(); !ok || total.Hundredths() != int64(10*500+8*1_000+2*9_000+100_000) || c.Build.Fresh() {
			t.Fatalf("a stale install cost is still shown but not fresh: %v %v fresh=%v", total, ok, c.Build.Fresh())
		}
		if c.Verdict.Mark != domain.MarkNone {
			t.Fatalf("no cheaper mark on stale cost data: %+v", c.Verdict)
		}
		if !containsReason(c.Build.Reasons(), domain.ReasonPriceStale) {
			t.Fatalf("reasons: %v", c.Build.Reasons())
		}
	})
	t.Run("a market nobody collected yet is no price, not zero", func(t *testing.T) {
		r := pricedRig(t, installs{cost: money.Known(p(t, 100_000))})
		rb := nodeOf(t, must(r.trees.Create(ctx, r.a, spec(true))), rareBit)
		if len(rb.Offers) != 2 || rb.Offers[0].Buy.State() != domain.Unknown {
			t.Fatalf("offers: %+v", rb.Offers)
		}
	})
}

func TestWithNoHubsThePageSaysSoAndPricesNothing(t *testing.T) {
	r := setupTrees(t)
	c := nodeOf(t, must(r.trees.Create(context.Background(), r.a, spec(true))), component)
	if len(c.Offers) != 0 || c.Verdict.Mark != domain.MarkNone {
		t.Fatalf("no hubs, no offers: %+v", c.Offers)
	}
	found := false
	for _, b := range c.Verdict.Blocks {
		found = found || b.Why == domain.BlockNoHub
	}
	if !found {
		t.Fatalf("blocks: %+v", c.Verdict.Blocks)
	}
}

func TestAPriceReadThatFailsFailsTheRefresh(t *testing.T) {
	r := pricedRig(t, installs{cost: money.Known(p(t, 1))})
	created := must(r.trees.Create(context.Background(), r.a, spec(true)))
	r.hubs.down = errDown
	if _, err := r.trees.Get(context.Background(), r.a, created.ID); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("hub ladders down: %v", err)
	}
	r.hubs.down = nil
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Installs = installs{down: errDown} })
	if _, err := r.trees.Get(context.Background(), r.a, created.ID); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("install quote down: %v", err)
	}
}

func containsReason(rs []domain.Reason, want domain.Reason) bool {
	for _, r := range rs {
		if r == want {
			return true
		}
	}
	return false
}
