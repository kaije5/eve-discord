package app_test

// L04 T4: batch ladder reads, the generalized hold and the regional baseline, over the real market
// data module, PostgreSQL and Redis, with the controlled ESI and a manual clock of hubs_e2e_test.go.

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

const (
	t4Domain       = 10000043
	t4Amarr        = 60008494
	t4ProfitHolder = "planning:profit:0123456789abcdef0123456789abcdef"
)

// newT4TwoRegionWorld adds the Domain and its Amarr station to the hub world.
func newT4TwoRegionWorld(t *testing.T) *marketWorld {
	t.Helper()
	w := newHubWorld(t)
	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, 'Domain', 'domain')`, t4Domain)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Amarr VIII', 't4Amarr viii', $2)`, t4Amarr, t4Domain)
	return w
}

func (w *marketWorld) holds(t *testing.T, holder string) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, $1)`, holder+":")
}

func TestLaddersAnswersEveryPairAsLadderDoes(t *testing.T) {
	w := newHubWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, "the tritanium ladder", func() bool {
		q, err := hubs.Ladder(ctx, jita, tritanium)
		return err == nil && q.State == market.Quoted
	})
	pairs := []app.HubPair{
		{Station: jita, Type: tritanium},       // quoted
		{Station: jita, Type: pyerite},         // not collected
		{Station: jitaMoon5, Type: tritanium},  // same market, another station: as Ladder says
		{Station: structureX, Type: tritanium}, // unknown location
		{Station: jita, Type: tritanium},       // repeated
	}
	got, err := hubs.Ladders(ctx, pairs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("answers = %d, want one per distinct pair (4)", len(got))
	}
	for _, p := range pairs {
		want, err := hubs.Ladder(ctx, p.Station, p.Type)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[p], want) {
			t.Fatalf("pair %+v: batch %+v, single %+v", p, got[p], want)
		}
	}
	if got[pairs[0]].State != market.Quoted || got[pairs[1]].State != market.NotCollected || got[pairs[3]].State != market.UnknownLocation {
		t.Fatalf("states = %v %v %v", got[pairs[0]].State, got[pairs[1]].State, got[pairs[3]].State)
	}
}

func TestTheFinderHoldsRegisterEachMarketOnceAndLeaveTheTreesAlone(t *testing.T) {
	w := newT4TwoRegionWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatal(err)
	}

	// Two hubs of one region and one of another: (Forge, 34), (Forge, 35), (Domain, 34), (Domain, 35).
	res, err := hubs.Hold(ctx, t4ProfitHolder, []uint64{jita, jitaMoon5, t4Amarr, structureX}, []id.Type{tritanium, pyerite, tritanium})
	if err != nil {
		t.Fatal(err)
	}
	if res.Markets != 4 || len(res.NoPriceHubs) != 1 || res.NoPriceHubs[0] != structureX {
		t.Fatalf("held = %+v, want 4 markets and the structure unpriced", res)
	}
	if got := w.holds(t, t4ProfitHolder); got != 4 {
		t.Fatalf("holders = %d, want 4", got)
	}
	// The tritanium market of the Forge has two holders now and one collection.
	if got := w.count(t, `SELECT COUNT(*) FROM market_data_subscriptions`); got != 4 {
		t.Fatalf("subscriptions = %d, want 4 shared markets", got)
	}
	if got := w.treeHolds(t, hubTree); got != 1 {
		t.Fatalf("the tree's holders = %d, want its own 1", got)
	}

	// The same call again changes nothing; a smaller one releases the rest; an empty one releases all.
	if _, err := hubs.Hold(ctx, t4ProfitHolder, []uint64{jita, jitaMoon5, t4Amarr}, []id.Type{pyerite, tritanium}); err != nil {
		t.Fatal(err)
	}
	if got := w.holds(t, t4ProfitHolder); got != 4 {
		t.Fatalf("holders after a repeat = %d, want 4", got)
	}
	if _, err := hubs.Hold(ctx, t4ProfitHolder, []uint64{jita}, []id.Type{pyerite}); err != nil {
		t.Fatal(err)
	}
	if got := w.holds(t, t4ProfitHolder); got != 1 {
		t.Fatalf("holders after shrinking = %d, want 1", got)
	}
	if _, err := hubs.Hold(ctx, t4ProfitHolder, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := w.holds(t, t4ProfitHolder); got != 0 {
		t.Fatalf("holders after an empty hold = %d, want 0", got)
	}
	if got := w.treeHolds(t, hubTree); got != 1 {
		t.Fatalf("the tree lost a holder: %d", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_data_subscriptions WHERE demand > 0`); got != 1 {
		t.Fatalf("live subscriptions = %d, want only the tree's", got)
	}

	// Release removes what is left and is repeatable.
	if _, err := hubs.Hold(ctx, t4ProfitHolder, []uint64{jita}, []id.Type{pyerite}); err != nil {
		t.Fatal(err)
	}
	if err := hubs.Release(ctx, t4ProfitHolder); err != nil {
		t.Fatal(err)
	}
	if err := hubs.Release(ctx, t4ProfitHolder); err != nil {
		t.Fatal(err)
	}
	if got := w.holds(t, t4ProfitHolder); got != 0 {
		t.Fatalf("holders after release = %d", got)
	}
}

func TestAHolderKeyThatCouldReachAnotherHoldersMarketsIsRefused(t *testing.T) {
	w := newHubWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	if _, err := hubs.HoldTree(ctx, hubTree, []uint64{jita}, []id.Type{tritanium}); err != nil {
		t.Fatal(err)
	}
	for _, holder := range []string{"", "planning", "planning:tree", "planning:tree:", "planning:profit", "planning:profit:", "planning:other:x", "alerts:x", "planning:tree:a:b", t4ProfitHolder + ":x"} {
		_, err := hubs.Hold(ctx, holder, []uint64{jita}, []id.Type{tritanium})
		var f *fault.Error
		if !errors.As(err, &f) || f.Category != fault.Validation {
			t.Fatalf("holder %q: err = %v, want a validation error", holder, err)
		}
		if err := hubs.Release(ctx, holder); !errors.As(err, &f) || f.Category != fault.Validation {
			t.Fatalf("release %q: err = %v, want a validation error", holder, err)
		}
	}
	if got := w.treeHolds(t, hubTree); got != 1 {
		t.Fatalf("a refused holder changed the tree's holds: %d", got)
	}
}

func TestTheFindersHoldsSurviveARedisWipeAndReconcile(t *testing.T) {
	w := newT4TwoRegionWorld(t)
	ctx := context.Background()
	if _, err := w.r.Hubs().Hold(ctx, t4ProfitHolder, []uint64{jita, t4Amarr}, []id.Type{tritanium, pyerite}); err != nil {
		t.Fatal(err)
	}
	w.stopApp(t)
	w.e.ns.Wipe(ctx)
	w.sql(t, `DELETE FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`)
	w.clk.Advance(time.Minute)
	w.startApp(t)
	if got := w.holds(t, t4ProfitHolder); got != 4 {
		t.Fatalf("holders after the restart = %d, want 4", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 8 {
		t.Fatalf("schedules after the restart = %d, want orders and history for four markets", got)
	}
}

func TestBaselinesAreRegionalKnownUnknownOrUnknownLocation(t *testing.T) {
	w := newT4TwoRegionWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	if _, err := hubs.Hold(ctx, t4ProfitHolder, []uint64{jita, t4Amarr}, []id.Type{tritanium, pyerite}); err != nil {
		t.Fatal(err)
	}
	today := int64(w.clk.Now()) / 86_400_000
	// Thirty complete days for tritanium in the Forge, at 1,000.00 and 10 units a day; none for the rest.
	w.sql(t, `INSERT INTO market_data_history (subscription_id, day, average, volume, order_count)
SELECT s.id, d, 100000, 10, 2 FROM market_data_subscriptions s, generate_series($1::bigint - 30, $1::bigint - 1) AS d WHERE s.region_id = $2 AND s.type_id = $3`, today, forgeRegion, tritanium)

	pairs := []app.HubPair{{Station: jita, Type: tritanium}, {Station: jitaMoon5, Type: tritanium}, {Station: jita, Type: pyerite}, {Station: t4Amarr, Type: tritanium}, {Station: structureX, Type: tritanium}}
	got, err := hubs.Baselines(ctx, pairs, 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pairs[:2] { // two stations of one region share the regional baseline
		b := got[p]
		if b.State != app.BaselineKnown || b.Baseline.Average.Hundredths() != 100000 || b.Baseline.DaysUsed != 30 {
			t.Fatalf("pair %+v: %+v, want the regional average 100000 over 30 days", p, b)
		}
	}
	for _, p := range pairs[2:4] { // collected but with no history: unknown, never zero
		if got[p].State != app.BaselineNoHistory || got[p].Baseline.Average.Hundredths() != 0 {
			t.Fatalf("pair %+v: %+v, want no history", p, got[p])
		}
	}
	if got[pairs[4]].State != app.BaselineUnknownLocation {
		t.Fatalf("structure: %+v, want unknown_location", got[pairs[4]])
	}
	if len(got) != 5 {
		t.Fatalf("answers = %d, want one per pair", len(got))
	}
}

// D4 ceiling: a finder workspace may hold 600 region-item markets. This records what registering
// them costs (one replace-all transaction), what a repeat and a shrink cost, and that 600 markets
// are 600 shared subscriptions with two schedules each. The bound is far above the measured time
// and only catches a change from one transaction to something that grows badly.
func TestHoldingSixHundredMarketsIsOneReplaceAndItsCostIsRecorded(t *testing.T) {
	w := newT4TwoRegionWorld(t)
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable) SELECT g, 'Item ' || g, 'item ' || g, 1 FROM generate_series(1000, 1599) AS g`)
	ctx := context.Background()
	hubs := w.r.Hubs()
	types := make([]id.Type, 0, 600)
	for n := 0; n < 600; n++ {
		types = append(types, id.Type(1000+n))
	}
	timed := func(what string, hub []uint64, ty []id.Type) app.Held {
		t.Helper()
		start := time.Now()
		res, err := hubs.Hold(ctx, t4ProfitHolder, hub, ty)
		took := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("D4 measurement: %s: %d markets held in %s", what, res.Markets, took.Round(time.Millisecond))
		if took > 30*time.Second {
			t.Fatalf("%s took %s", what, took)
		}
		return res
	}
	if res := timed("first hold, one hub", []uint64{jita}, types); res.Markets != 600 {
		t.Fatalf("held = %+v", res)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 1200 {
		t.Fatalf("schedules = %d, want orders and history for 600 markets", got)
	}
	timed("repeat of the same hold", []uint64{jita}, types)
	if res := timed("second region added (1,200 markets)", []uint64{jita, t4Amarr}, types); res.Markets != 1200 {
		t.Fatalf("held = %+v", res)
	}
	timed("shrunk back to 100 markets", []uint64{jita}, types[:100])
	if got := w.holds(t, t4ProfitHolder); got != 100 {
		t.Fatalf("holders = %d, want 100", got)
	}
	start := time.Now()
	if err := hubs.Release(ctx, t4ProfitHolder); err != nil {
		t.Fatal(err)
	}
	t.Logf("D4 measurement: release of 100 markets in %s", time.Since(start).Round(time.Millisecond))
}

func TestRegionNamesTheRegionOfAnNPCStationAndNothingForAStructure(t *testing.T) {
	w := newT4TwoRegionWorld(t)
	ctx := context.Background()
	hubs := w.r.Hubs()
	for station, want := range map[uint64]id.Region{jita: forgeRegion, jitaMoon5: forgeRegion, t4Amarr: t4Domain} {
		got, found, err := hubs.Region(ctx, station)
		if err != nil || !found || got != want {
			t.Errorf("station %d: region %d found %v err %v, want %d", station, got, found, err, want)
		}
	}
	if _, found, err := hubs.Region(ctx, structureX); err != nil || found {
		t.Errorf("a structure has no region: found %v err %v", found, err)
	}
}
