// Package domain holds the pure market rules: reducing orders to best prices, answering scope
// questions and judging freshness. No HTTP, SQL or job types.
package domain

import (
	"math"
	"slices"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// Order is one order reduced to what pricing needs.
type Order struct {
	LocationID   uint64
	IsBuy        bool
	Price        money.Price
	VolumeRemain uint32
	MinVolume    uint32
}

// LocationBest is the best prices at one location over eligible orders only.
type LocationBest struct {
	LocationID uint64
	BestSell   *money.Price
	SellVolume uint64
	BestBuy    *money.Price
	BuyVolume  uint64
}

// eligible: units remain and, for a buy order, a one-unit seller can fill it.
func eligible(o Order) bool { return o.VolumeRemain > 0 && (!o.IsBuy || o.MinVolume <= 1) }

// Aggregate returns one row per location with at least one eligible order, sorted by location.
func Aggregate(orders []Order) []LocationBest {
	rows := map[uint64]*LocationBest{}
	for _, o := range orders {
		if !eligible(o) {
			continue
		}
		row := rows[o.LocationID]
		if row == nil {
			row = &LocationBest{LocationID: o.LocationID}
			rows[o.LocationID] = row
		}
		p := o.Price
		if o.IsBuy {
			if row.BestBuy == nil || p.Hundredths() > row.BestBuy.Hundredths() {
				row.BestBuy = &p
			}
			row.BuyVolume += uint64(o.VolumeRemain)
		} else {
			if row.BestSell == nil || p.Hundredths() < row.BestSell.Hundredths() {
				row.BestSell = &p
			}
			row.SellVolume += uint64(o.VolumeRemain)
		}
	}
	out := make([]LocationBest, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b LocationBest) int {
		switch {
		case a.LocationID < b.LocationID:
			return -1
		case a.LocationID > b.LocationID:
			return 1
		}
		return 0
	})
	return out
}

// PriceInScope is the best price for a side among the rows inside the scope; nil when no order
// matches, never zero.
func PriceInScope(rows []LocationBest, scope market.Scope, side market.Side) *money.Price {
	var best *money.Price
	for _, r := range rows {
		if !scope.Includes(r.LocationID) {
			continue
		}
		var p *money.Price
		if side == market.Sell {
			p = r.BestSell
		} else {
			p = r.BestBuy
		}
		if p == nil {
			continue
		}
		if best == nil || (side == market.Sell && p.Hundredths() < best.Hundredths()) || (side == market.Buy && p.Hundredths() > best.Hundredths()) {
			v := *p
			best = &v
		}
	}
	return best
}

// FreshnessBasis is the time a price's age is counted from: the later of its observation and the
// last time ESI confirmed the book unchanged (a 304). A zero confirmation means none. The
// observation itself never moves: it is the time of the data, and alerts and "what changed" rest on
// it.
func FreshnessBasis(observedAt, confirmedAt clock.Millis) clock.Millis {
	return max(observedAt, confirmedAt)
}

// FreshnessOf compares an observation's age with the limit. An age equal to the limit is still
// fresh; no observation is Unavailable and one stamped in the future is fresh.
func FreshnessOf(observedAt *clock.Millis, now clock.Millis, limit time.Duration) market.Freshness {
	if observedAt == nil {
		return market.Freshness{Kind: market.Unavailable}
	}
	var ageMs int64
	if now > *observedAt {
		ageMs = int64(now) - int64(*observedAt)
		if ageMs < 0 { // subtraction overflowed: saturate
			ageMs = math.MaxInt64
		}
	}
	const maxMs = int64(math.MaxInt64 / int64(time.Millisecond))
	age := time.Duration(min(ageMs, maxMs)) * time.Millisecond
	if age <= limit {
		return market.Freshness{Kind: market.Fresh}
	}
	return market.Freshness{Kind: market.Stale, Age: age}
}

// Quote is the spot quote of one market from its latest snapshot. A nil observedAt means no
// snapshot was ever stored: no price, no time, Unavailable.
func Quote(orders []Order, observedAt *clock.Millis, now clock.Millis, limit time.Duration, scope market.Scope, side market.Side) market.Observation {
	if observedAt == nil {
		return market.Observation{Freshness: market.Freshness{Kind: market.Unavailable}}
	}
	return market.Observation{
		Price:      PriceInScope(Aggregate(orders), scope, side),
		ObservedAt: observedAt,
		Freshness:  FreshnessOf(observedAt, now, limit),
	}
}
