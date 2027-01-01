package application

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// Reader answers the questions other modules ask about a shared market. It never starts a
// collection: a market nobody holds simply has no (or stale) data.
type Reader struct {
	store     ReadStore
	clk       clock.Clock
	freshness time.Duration
}

// NewReader returns a reader that calls an observation stale after freshnessLimit.
func NewReader(store ReadStore, clk clock.Clock, freshnessLimit time.Duration) *Reader {
	return &Reader{store: store, clk: clk, freshness: freshnessLimit}
}

// Price is the best current price in a scope and on a side, with its observation time and
// freshness. No snapshot is Unavailable; a fresh snapshot without a matching order has no price.
func (r *Reader) Price(ctx context.Context, m market.Market, scope market.Scope, side market.Side) (market.Observation, error) {
	snap, err := r.store.Snapshot(ctx, m)
	if err != nil {
		return market.Observation{}, err
	}
	if snap == nil {
		return market.Observation{Freshness: market.Freshness{Kind: market.Unavailable}}, nil
	}
	observed := snap.ObservedAt
	basis := domain.FreshnessBasis(observed, snap.ConfirmedAt)
	return market.Observation{
		Price:      domain.PriceInScope(snap.Locations, scope, side),
		ObservedAt: &observed,
		Freshness:  domain.FreshnessOf(&basis, r.clk.Now(), r.freshness),
	}, nil
}

// Baseline is the regional volume-weighted average over the window's complete days, computed
// from the stored days for the current UTC day on every read, so a day that left the window never
// lingers. nil means no baseline: never zero. ComputedAt is the stored revision (zero when no
// stored row exists), read in the same transaction as the days.
func (r *Reader) Baseline(ctx context.Context, m market.Market, windowDays uint32) (*market.Baseline, error) {
	today := domain.DayContaining(r.clk.Now())
	days, revision, err := r.store.History(ctx, m, domain.UnixDay(int64(today)-int64(windowDays)), windowDays)
	if err != nil {
		return nil, err
	}
	b, ok, err := domain.ComputeBaseline(days, today, windowDays)
	if err != nil || !ok {
		return nil, err
	}
	b.ComputedAt = revision
	return &b, nil
}

// Baselines answers Baseline for every market in one store read. A market with no baseline is
// absent from the answer, never present with a zero average. A repeated market is asked once.
func (r *Reader) Baselines(ctx context.Context, ms []market.Market, windowDays uint32) (map[market.Market]market.Baseline, error) {
	out := map[market.Market]market.Baseline{}
	seen := make(map[market.Market]struct{}, len(ms))
	distinct := make([]market.Market, 0, len(ms))
	for _, m := range ms {
		if _, dup := seen[m]; !dup {
			seen[m] = struct{}{}
			distinct = append(distinct, m)
		}
	}
	if len(distinct) == 0 {
		return out, nil
	}
	today := domain.DayContaining(r.clk.Now())
	stored, err := r.store.HistoryMany(ctx, distinct, domain.UnixDay(int64(today)-int64(windowDays)), windowDays)
	if err != nil {
		return nil, err
	}
	for m, h := range stored {
		b, ok, err := domain.ComputeBaseline(h.Days, today, windowDays)
		if err != nil {
			return nil, err
		}
		if ok {
			b.ComputedAt = h.Revision
			out[m] = b
		}
	}
	return out, nil
}
