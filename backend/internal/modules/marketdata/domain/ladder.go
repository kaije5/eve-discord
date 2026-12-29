package domain

import (
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// MaxLevels is how many price levels are kept per side and location (ADR 0031).
const MaxLevels = 10

// Level is one price and the units offered or wanted at exactly that price.
type Level struct {
	Price  money.Price
	Volume uint64
}

// LocationLadder is the kept levels of one location. Asks run cheapest first, bids highest first.
type LocationLadder struct {
	LocationID uint64
	Asks, Bids []Level
	// AsksTruncated and BidsTruncated: more distinct prices existed than were kept.
	AsksTruncated, BidsTruncated bool
}

// cut returns the best MaxLevels of one side, best first, and whether more existed.
func cut(prices map[int64]uint64, bestIsHighest bool) ([]Level, bool) {
	keys := make([]int64, 0, len(prices))
	for p := range prices {
		keys = append(keys, p)
	}
	slices.Sort(keys)
	if bestIsHighest {
		slices.Reverse(keys)
	}
	truncated := len(keys) > MaxLevels
	if truncated {
		keys = keys[:MaxLevels]
	}
	out := make([]Level, 0, len(keys))
	for _, k := range keys {
		price, err := money.NewPrice(k)
		if err != nil { // a key came from a valid price
			continue
		}
		out = append(out, Level{Price: price, Volume: prices[k]})
	}
	return out, truncated
}

// Ladders returns one ladder per location with at least one eligible order, sorted by location.
// Eligibility is that of Aggregate, so a ladder always agrees with the best-price row.
func Ladders(orders []Order) []LocationLadder {
	type book struct{ asks, bids map[int64]uint64 }
	books := map[uint64]*book{}
	for _, o := range orders {
		if !eligible(o) {
			continue
		}
		b := books[o.LocationID]
		if b == nil {
			b = &book{asks: map[int64]uint64{}, bids: map[int64]uint64{}}
			books[o.LocationID] = b
		}
		side := b.asks
		if o.IsBuy {
			side = b.bids
		}
		side[o.Price.Hundredths()] += uint64(o.VolumeRemain)
	}
	out := make([]LocationLadder, 0, len(books))
	for loc, b := range books {
		l := LocationLadder{LocationID: loc}
		l.Asks, l.AsksTruncated = cut(b.asks, false)
		l.Bids, l.BidsTruncated = cut(b.bids, true)
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b LocationLadder) int {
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
