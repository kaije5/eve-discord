package application

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// Stations names the region of an NPC station of the static data.
type Stations interface {
	Station(ctx context.Context, stationID uint64) (name string, region id.Region, found bool, err error)
}

// DepthReader answers depth questions from the stored ladders. Like Reader it never starts a
// collection: demand is declared through Demand.
type DepthReader struct {
	store     DepthStore
	stations  Stations
	clk       clock.Clock
	freshness time.Duration
}

// NewDepthReader returns a reader that calls a quote stale after freshnessLimit.
func NewDepthReader(store DepthStore, stations Stations, clk clock.Clock, freshnessLimit time.Duration) *DepthReader {
	return &DepthReader{store: store, stations: stations, clk: clk, freshness: freshnessLimit}
}

// Depth is the ladders of an item at a location. A location that is not an NPC station answers
// UnknownLocation (its market cannot be named); a market without a snapshot that kept ladders
// answers NotCollected. Neither carries prices.
func (r *DepthReader) Depth(ctx context.Context, location uint64, t id.Type) (market.DepthQuote, error) {
	_, region, found, err := r.stations.Station(ctx, location)
	if err != nil {
		return market.DepthQuote{}, err
	}
	if !found {
		return market.NoPrices(market.UnknownLocation), nil
	}
	levels, err := r.store.Levels(ctx, market.Market{Region: region, Type: t}, location)
	if err != nil {
		return market.DepthQuote{}, err
	}
	if levels == nil {
		return market.NoPrices(market.NotCollected), nil
	}
	observed := levels.ObservedAt
	q := market.DepthQuote{State: market.Quoted, ObservedAt: &observed, Freshness: domain.FreshnessOf(&observed, r.clk.Now(), r.freshness),
		AsksTruncated: levels.AsksTruncated, BidsTruncated: levels.BidsTruncated}
	for _, l := range levels.Asks {
		q.Asks = append(q.Asks, market.DepthLevel{Price: l.Price, Volume: l.Volume})
	}
	for _, l := range levels.Bids {
		q.Bids = append(q.Bids, market.DepthLevel{Price: l.Price, Volume: l.Volume})
	}
	return q, nil
}
