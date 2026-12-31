package app_test

// L03 T3: the hub reads and market demand a build tree needs, over the real market data module,
// PostgreSQL, Redis and the scheduler. ESI is the controlled server of market_e2e_test.go and the
// clock is manual, so nothing waits for time to pass. The tests poll only for work that runs in
// the background loops.

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

const (
	pyerite    = 35
	jitaMoon5  = 60003761          // a second NPC station of the same region
	structureX = 1_021_000_000_001 // a player structure: not an NPC station of the static data
	hubTree    = "t-100"
)

// newHubWorld is a market world that also knows a second type and a second station of the Forge.
func newHubWorld(t *testing.T) *marketWorld {
	t.Helper()
	w := newMarketWorld(t)
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES ($1, 'Pyerite', 'pyerite', 1)`, pyerite)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 5', 'jita iv - moon 5', $2)`, jitaMoon5, forgeRegion)
	return w
}

func (w *marketWorld) treeHolds(t *testing.T, tree string) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, $1)`, "planning:tree:"+tree+":")
}

func TestATreesHoldsRegisterEachRegionAndTypeOnceHoweverManyHubsShareARegion(t *testing.T) {
	w := newHubWorld(t)
	hubs := w.r.Hubs()
	ctx := context.Background()

	res, err := hubs.HoldTree(ctx, hubTree, []uint64{jita, jitaMoon5}, []id.Type{tritanium, pyerite, tritanium})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if res.Markets != 2 || len(res.NoPriceHubs) != 0 {
		t.Fatalf("result = %+v, want 2 markets and no unpriced hub", res)
	}
	if got := w.treeHolds(t, hubTree); got != 2 {
		t.Fatalf("holders = %d, want one per (region, type): 2", got)
	}
	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 2 {
		t.Fatalf("demand = %d, want 2", got)
	}

	// Holding the same tree again changes nothing.
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita, jitaMoon5}, []id.Type{pyerite, tritanium}); err != nil {
		t.Fatalf("second hold: %v", err)
	}
	if got := w.treeHolds(t, hubTree); got != 2 {
		t.Fatalf("holders after a repeat = %d, want 2", got)
	}

	// A smaller tree drops the part it no longer needs.
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	if got := w.treeHolds(t, hubTree); got != 1 {
		t.Fatalf("holders after shrinking = %d, want 1", got)
	}
}

func TestAStructureHubHoldsNothingAndAnswersUnknownLocation(t *testing.T) {
	w := newHubWorld(t)
	hubs := w.r.Hubs()
	ctx := context.Background()

	res, err := hubs.HoldTree(ctx, hubTree, []uint64{jita, structureX}, []id.Type{tritanium})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if res.Markets != 1 || len(res.NoPriceHubs) != 1 || res.NoPriceHubs[0] != structureX {
		t.Fatalf("result = %+v, want one market and the structure named as unpriced", res)
	}
	if got := w.treeHolds(t, hubTree); got != 1 {
		t.Fatalf("holders = %d, want 1: a structure has no region to collect", got)
	}
	q, err := hubs.Ladder(ctx, structureX, tritanium)
	if err != nil {
		t.Fatalf("ladder: %v", err)
	}
	if q.State != market.UnknownLocation || len(q.Asks) != 0 || len(q.Bids) != 0 {
		t.Fatalf("quote = %+v, want unknown_location without prices", q)
	}
}

func TestReleasingATreeRemovesItsHoldsAndKeepsAnotherTreesMarket(t *testing.T) {
	w := newHubWorld(t)
	hubs := w.r.Hubs()
	ctx := context.Background()

	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium, pyerite}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	if _, err := hubs.HoldTree(ctx, "t-200", []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatalf("second tree: %v", err)
	}
	if err := hubs.ReleaseTree(ctx, hubTree); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := w.treeHolds(t, hubTree); got != 0 {
		t.Fatalf("holders after release = %d, want 0", got)
	}
	if got := w.treeHolds(t, "t-200"); got != 1 {
		t.Fatalf("the other tree's holders = %d, want 1", got)
	}
	// Tritanium is still wanted by the other tree; pyerite is wanted by nobody.
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-orders:%'`); got != 1 {
		t.Fatalf("order schedules = %d, want only the market the other tree still holds", got)
	}
	// Releasing twice does nothing.
	if err := hubs.ReleaseTree(ctx, hubTree); err != nil {
		t.Fatalf("second release: %v", err)
	}
}

func TestATreeIdThatIsAPrefixOfAnotherNeverReleasesTheOther(t *testing.T) {
	w := newHubWorld(t)
	hubs := w.r.Hubs()
	ctx := context.Background()
	if _, err := hubs.HoldTree(ctx, "t-1", []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatal(err)
	}
	if _, err := hubs.HoldTree(ctx, "t-10", []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatal(err)
	}
	if err := hubs.ReleaseTree(ctx, "t-1"); err != nil {
		t.Fatal(err)
	}
	if got := w.treeHolds(t, "t-10"); got != 1 {
		t.Fatalf("t-10 holders = %d, want 1", got)
	}
}

func TestReconcileRebuildsTheSchedulesAfterARedisWipe(t *testing.T) {
	w := newHubWorld(t)
	ctx := context.Background()
	if _, err := w.r.Hubs().HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium, pyerite}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	w.stopApp(t)

	// Redis is gone, and the schedules with it. PostgreSQL still has the holders and the counts,
	// which are the source of truth; Reconcile rebuilds the schedules from them.
	w.e.ns.Wipe(ctx)
	w.sql(t, `DELETE FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`)
	w.clk.Advance(time.Minute)
	w.startApp(t)

	if got := w.treeHolds(t, hubTree); got != 2 {
		t.Fatalf("holders after the restart = %d, want 2", got)
	}
	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 2 {
		t.Fatalf("demand after the restart = %d, want 2", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 4 {
		t.Fatalf("schedules after the restart = %d, want orders and history for both markets", got)
	}
	// The rebuilt market collects again and a ladder appears.
	w.waitFor(t, "a ladder after the rebuild", func() bool {
		q, err := w.r.Hubs().Ladder(ctx, jita, tritanium)
		return err == nil && q.State == market.Quoted
	})
}

// This test records what D5 needs: how long a first hub price takes after a hold. The clock is
// manual, so the time that matters is how far the application clock has to move (none: a new
// schedule is due at the instant of the hold) and how long the real loops take to turn that into
// a stored ladder against a local ESI. A production host adds ESI latency and the scheduler
// interval, which is WORKERS__SCHEDULER_INTERVAL_SECS (default 5).
func TestTheFirstHubPriceAfterAHoldNeedsNoClockMovementAndIsFresh(t *testing.T) {
	w := newHubWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	if q, err := hubs.Ladder(ctx, jita, tritanium); err != nil || q.State != market.NotCollected {
		t.Fatalf("before the hold: %+v, %v; want not collected", q, err)
	}

	held := w.clk.Now()
	wall := time.Now()
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatalf("hold: %v", err)
	}
	var quote market.DepthQuote
	w.waitFor(t, "the first ladder", func() bool {
		q, err := hubs.Ladder(ctx, jita, tritanium)
		quote = q
		return err == nil && q.State == market.Quoted
	})
	elapsed := time.Since(wall)

	if moved := int64(w.clk.Now() - held); moved != 0 {
		t.Fatalf("the application clock moved %d ms before the first price: a new schedule must be due at once", moved)
	}
	if quote.Freshness.Kind != market.Fresh {
		t.Fatalf("freshness = %v, want fresh: the first observation is as old as the collection", quote.Freshness.Kind)
	}
	t.Logf("D5 measurement: first hub price %s after the hold in wall time with a local ESI, 0 ms of application clock (scheduler interval %s)",
		elapsed.Round(time.Millisecond), w.cfg.Workers.SchedulerInterval)
}
