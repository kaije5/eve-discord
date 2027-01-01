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

// DepthKey is one question of a batch: the ladders of an item at a location.
type DepthKey struct {
	Location uint64
	Type     id.Type
}

// Depths answers Depth for every key, reading the stored ladders of all collectable keys in one
// round trip. Each answer equals what Depth gives for the same key; a repeated key is asked once and
// each station is resolved once. It never starts a collection.
func (r *DepthReader) Depths(ctx context.Context, keys []DepthKey) (map[DepthKey]market.DepthQuote, error) {
	out := make(map[DepthKey]market.DepthQuote, len(keys))
	regions := map[uint64]*id.Region{} // nil: not an NPC station
	var ask []LevelKey
	asked := map[LevelKey]struct{}{}
	byLevel := map[DepthKey]LevelKey{}
	for _, k := range keys {
		if _, done := out[k]; done {
			continue
		}
		region, seen := regions[k.Location]
		if !seen {
			_, rg, found, err := r.stations.Station(ctx, k.Location)
			if err != nil {
				return nil, err
			}
			if found {
				region = &rg
			}
			regions[k.Location] = region
		}
		if region == nil {
			out[k] = market.NoPrices(market.UnknownLocation)
			continue
		}
		lk := LevelKey{Market: market.Market{Region: *region, Type: k.Type}, Location: k.Location}
		byLevel[k] = lk
		out[k] = market.DepthQuote{} // placeholder so a repeat is skipped
		if _, dup := asked[lk]; !dup {
			asked[lk] = struct{}{}
			ask = append(ask, lk)
		}
	}
	if len(ask) == 0 {
		return out, nil
	}
	stored, err := r.store.LevelsMany(ctx, ask)
	if err != nil {
		return nil, err
	}
	now := r.clk.Now()
	for k, lk := range byLevel {
		out[k] = r.quote(stored[lk], now)
	}
	return out, nil
}

// quote turns stored levels into a quote; no stored levels is NotCollected.
func (r *DepthReader) quote(levels *StoredLevels, now clock.Millis) market.DepthQuote {
	if levels == nil {
		return market.NoPrices(market.NotCollected)
	}
	observed := levels.ObservedAt
	basis := domain.FreshnessBasis(observed, levels.ConfirmedAt)
	q := market.DepthQuote{State: market.Quoted, ObservedAt: &observed, Freshness: domain.FreshnessOf(&basis, now, r.freshness),
		AsksTruncated: levels.AsksTruncated, BidsTruncated: levels.BidsTruncated}
	for _, l := range levels.Asks {
		q.Asks = append(q.Asks, market.DepthLevel{Price: l.Price, Volume: l.Volume})
	}
	for _, l := range levels.Bids {
		q.Bids = append(q.Bids, market.DepthLevel{Price: l.Price, Volume: l.Volume})
	}
	return q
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
	return r.quote(levels, r.clk.Now()), nil
}
