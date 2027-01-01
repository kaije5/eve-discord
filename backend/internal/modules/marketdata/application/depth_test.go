package application_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

type fakeStations struct{ region id.Region }

func (f fakeStations) Station(_ context.Context, s uint64) (string, id.Region, bool, error) {
	if s != 60003760 {
		return "", 0, false, nil
	}
	return "Jita IV", f.region, true, nil
}

type fakeDepth struct {
	levels *application.StoredLevels
	asked  market.Market
	// many answers LevelsMany; manyCalls counts the round trips.
	many      map[application.LevelKey]*application.StoredLevels
	manyCalls int
	manyAsked []application.LevelKey
}

func (f *fakeDepth) LevelsMany(_ context.Context, keys []application.LevelKey) (map[application.LevelKey]*application.StoredLevels, error) {
	f.manyCalls++
	f.manyAsked = keys
	return f.many, nil
}

func (f *fakeDepth) Levels(_ context.Context, m market.Market, _ uint64) (*application.StoredLevels, error) {
	f.asked = m
	return f.levels, nil
}

func TestDepthNamesWhyThereAreNoPrices(t *testing.T) {
	clk := clock.NewManual(t0)
	store := &fakeDepth{}
	r := application.NewDepthReader(store, fakeStations{10000002}, clk, time.Hour)
	q, err := r.Depth(context.Background(), 1_000_000_000_001, 34) // a structure: not an NPC station
	if err != nil || q.State != market.UnknownLocation || q.Freshness.Kind != market.Unavailable || len(q.Asks)+len(q.Bids) != 0 {
		t.Fatalf("structure = %+v %v", q, err)
	}
	q, err = r.Depth(context.Background(), 60003760, 34)
	if err != nil || q.State != market.NotCollected || q.ObservedAt != nil {
		t.Fatalf("no ladders stored = %+v %v", q, err)
	}
	if store.asked != (market.Market{Region: 10000002, Type: 34}) {
		t.Fatalf("asked %+v: the region comes from the station", store.asked)
	}
}

func TestDepthCarriesLevelsFlagsObservationAndFreshness(t *testing.T) {
	clk := clock.NewManual(t0)
	store := &fakeDepth{levels: &application.StoredLevels{ObservedAt: t0 - 1000,
		Asks: []domain.Level{{Price: price(500), Volume: 4}}, Bids: []domain.Level{{Price: price(400), Volume: 9}}, AsksTruncated: true}}
	r := application.NewDepthReader(store, fakeStations{10000002}, clk, time.Hour)
	q, err := r.Depth(context.Background(), 60003760, 34)
	if err != nil || q.State != market.Quoted || *q.ObservedAt != t0-1000 || q.Freshness.Kind != market.Fresh || !q.AsksTruncated || q.BidsTruncated {
		t.Fatalf("quote = %+v %v", q, err)
	}
	if len(q.Asks) != 1 || q.Asks[0].Price.Hundredths() != 500 || q.Asks[0].Volume != 4 || q.Bids[0].Volume != 9 {
		t.Fatalf("levels = %+v", q)
	}
	clk.Advance(2 * time.Hour)
	q, _ = r.Depth(context.Background(), 60003760, 34)
	if q.Freshness.Kind != market.Stale {
		t.Fatalf("freshness = %v, want stale", q.Freshness.Kind)
	}
}

func TestACollectionStoresTheLaddersOfTheBookWithTheSnapshot(t *testing.T) {
	store := newStore()
	src := &fakeOrders{res: application.OrdersResult{Orders: book(), ObservedAt: t0}}
	if _, err := orders(clock.NewManual(t0), store, src, false).Collect(context.Background(), job(), "c"); err != nil {
		t.Fatal(err)
	}
	got := store.stored[0]
	if !got.WithLevels || len(got.Ladders) != 1 || got.Ladders[0].Asks[0].Volume != 10 || got.Ladders[0].Bids[0].Price.Hundredths() != 900 {
		t.Fatalf("snapshot = %+v", got)
	}
}

// A location the collection saw but that had no orders is a quoted market with nothing on either
// side: no price, never a price of zero.
func TestALocationWithoutOrdersIsQuotedEmptyNotZero(t *testing.T) {
	clk := clock.NewManual(t0)
	store := &fakeDepth{levels: &application.StoredLevels{ObservedAt: t0 - 1000}}
	r := application.NewDepthReader(store, fakeStations{10000002}, clk, time.Hour)
	q, err := r.Depth(context.Background(), 60003760, 34)
	if err != nil || q.State != market.Quoted || len(q.Asks) != 0 || len(q.Bids) != 0 || q.AsksTruncated || q.BidsTruncated {
		t.Fatalf("quote = %+v %v", q, err)
	}
}

type countingStations struct {
	fakeStations
	asked map[uint64]int
}

func (c *countingStations) Station(ctx context.Context, s uint64) (string, id.Region, bool, error) {
	c.asked[s]++
	return c.fakeStations.Station(ctx, s)
}

func TestDepthsAnswersEachPairAsDepthDoesInOneStoreRead(t *testing.T) {
	clk := clock.NewManual(t0)
	forge := market.Market{Region: 10000002, Type: 34}
	quoted := &application.StoredLevels{ObservedAt: t0 - 1000, Asks: []domain.Level{{Price: price(500), Volume: 4}}, Bids: []domain.Level{{Price: price(400), Volume: 9}}, BidsTruncated: true}
	store := &fakeDepth{many: map[application.LevelKey]*application.StoredLevels{
		{Market: forge, Location: 60003760}: quoted, // quoted
		// (35, 60003760) is absent: not collected
	}}
	stations := &countingStations{fakeStations: fakeStations{10000002}, asked: map[uint64]int{}}
	r := application.NewDepthReader(store, stations, clk, time.Hour)
	keys := []application.DepthKey{
		{Location: 60003760, Type: 34}, {Location: 60003760, Type: 35}, {Location: 1_000_000_000_001, Type: 34},
		{Location: 60003760, Type: 34}, // a duplicate is asked once
	}
	got, err := r.Depths(context.Background(), keys)
	if err != nil || len(got) != 3 {
		t.Fatalf("Depths = %+v %v", got, err)
	}
	if store.manyCalls != 1 || len(store.manyAsked) != 2 {
		t.Fatalf("store reads = %d for %d keys: want one read of the two collectable pairs", store.manyCalls, len(store.manyAsked))
	}
	if stations.asked[60003760] != 1 || stations.asked[1_000_000_000_001] != 1 {
		t.Fatalf("stations asked %v: each location once", stations.asked)
	}
	for _, k := range keys {
		want, err := application.NewDepthReader(&fakeDepth{levels: store.many[application.LevelKey{Market: market.Market{Region: 10000002, Type: k.Type}, Location: k.Location}]}, fakeStations{10000002}, clk, time.Hour).Depth(context.Background(), k.Location, k.Type)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[k], want) {
			t.Fatalf("pair %+v: batch %+v, single %+v", k, got[k], want)
		}
	}
	if got[keys[2]].State != market.UnknownLocation || got[keys[1]].State != market.NotCollected || got[keys[0]].State != market.Quoted {
		t.Fatalf("states = %v %v %v", got[keys[0]].State, got[keys[1]].State, got[keys[2]].State)
	}
}

func TestDepthsOfNothingReadsNothing(t *testing.T) {
	store := &fakeDepth{}
	r := application.NewDepthReader(store, fakeStations{10000002}, clock.NewManual(t0), time.Hour)
	got, err := r.Depths(context.Background(), nil)
	if err != nil || len(got) != 0 || store.manyCalls != 0 {
		t.Fatalf("Depths(nil) = %+v %v, %d reads", got, err, store.manyCalls)
	}
}
