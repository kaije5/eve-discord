package market

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// DepthLevel is one price of an order book side: the units offered or wanted at exactly that price.
type DepthLevel struct {
	Price  money.Price
	Volume uint64
}

// DepthState says whether a depth quote exists, and if not why.
type DepthState uint8

const (
	// UnknownLocation: the location is not an NPC station of the static data (a structure or an
	// unknown id), so its region and market cannot be named.
	UnknownLocation DepthState = iota + 1
	// NotCollected: the market is known but no complete snapshot with stored levels exists. A
	// snapshot written before depth was kept answers this, never an empty book.
	NotCollected
	// Quoted: levels exist (possibly none on a side).
	Quoted
)

func (s DepthState) String() string {
	switch s {
	case UnknownLocation:
		return "unknown_location"
	case NotCollected:
		return "not_collected"
	case Quoted:
		return "quoted"
	}
	return "invalid"
}

// DepthQuote is the collected order ladders of one item at one location. Asks are sell orders,
// cheapest first; Bids are buy orders, highest first. Only the best levels are kept: a true
// truncated flag means more units exist beyond the last level at worse prices, so a quantity
// larger than the ladder is partly unpriced, never priced at the last level. Buy orders that
// require a minimum volume above one are left out, so bids are a lower bound.
type DepthQuote struct {
	State         DepthState
	ObservedAt    *clock.Millis
	Freshness     Freshness
	Asks, Bids    []DepthLevel
	AsksTruncated bool
	BidsTruncated bool
}

// NoPrices is a quote that carries no prices.
func NoPrices(state DepthState) DepthQuote {
	return DepthQuote{State: state, Freshness: Freshness{Kind: Unavailable}}
}
