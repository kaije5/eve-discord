package application_test

import (
	"context"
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
