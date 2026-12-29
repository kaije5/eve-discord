package domain

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// ItemKind is what kind of stack an item is. Only plain stacks have a market price.
type ItemKind uint8

const (
	Stack ItemKind = iota + 1
	// Singleton: assembled, or an original blueprint. Not priced from orders.
	Singleton
	BlueprintCopy
)

func (k ItemKind) String() string {
	switch k {
	case Stack:
		return "stack"
	case Singleton:
		return "singleton"
	case BlueprintCopy:
		return "blueprint_copy"
	}
	return "invalid"
}

// ParseItemKind reads the stored text.
func ParseItemKind(s string) (ItemKind, bool) {
	switch s {
	case "stack":
		return Stack, true
	case "singleton":
		return Singleton, true
	case "blueprint_copy":
		return BlueprintCopy, true
	}
	return 0, false
}

// Basis is the side of the book a line is valued on.
type Basis uint8

const (
	Bid Basis = iota + 1
	Ask
)

func (b Basis) String() string {
	if b == Bid {
		return "bid"
	}
	return "ask"
}

// LineInput is one item line to value.
type LineInput struct {
	Type     id.Type
	Quantity uint64
	Side     Side
	Kind     ItemKind
}

// LineStatus says what a line's price rests on.
type LineStatus uint8

const (
	// Priced: every unit is covered by fresh order levels.
	Priced LineStatus = iota + 1
	// Partial: fewer units than the quantity are covered; the rest is unpriced, never guessed.
	Partial
	// Stale: a quote exists but is older than the freshness limit: not used.
	Stale
	// NoOrders: the market is collected and has no order on this side at the location.
	NoOrders
	// NotCollected: no complete snapshot with ladders of this market exists yet.
	NotCollected
	// UnknownLocation: the location is not an NPC station of the static data.
	UnknownLocation
	// Unpriced: a blueprint copy, an original blueprint or an assembled item, or a price that
	// does not fit.
	Unpriced
)

func (s LineStatus) String() string {
	switch s {
	case Priced:
		return "priced"
	case Partial:
		return "partial"
	case Stale:
		return "stale"
	case NoOrders:
		return "no_orders"
	case NotCollected:
		return "not_collected"
	case UnknownLocation:
		return "unknown_location"
	case Unpriced:
		return "unpriced"
	}
	return "invalid"
}

// AppraisedLine is one valued line. A line with no price has Value zero and a status that says why:
// it is never zero ISK.
type AppraisedLine struct {
	Type           id.Type
	Quantity       uint64
	Side           Side
	Basis          Basis
	Status         LineStatus
	PricedQuantity uint64
	// Value is the ISK for PricedQuantity units.
	Value money.Price
	// LadderCut: more units exist beyond the stored levels at worse prices.
	LadderCut  bool
	ObservedAt *clock.Millis
}

// PricedLine is a line with the quote of its location.
type PricedLine struct {
	Input LineInput
	Quote market.DepthQuote
}

// Appraisal combines the lines of one contract. Every figure is an estimate.
type Appraisal struct {
	Lines []AppraisedLine
	// ReceiveLiquidation is the bids for the priced units of items received; GiveReplacement the
	// asks for the priced units of items given. A sum that does not fit shows as zero and leaves
	// no net estimate.
	ReceiveLiquidation, GiveReplacement money.Price
	// IskIn and IskOut are the stated terms, not estimates.
	IskIn, IskOut money.Price
	// Complete: every line is fully priced from fresh data and the estimate fits.
	Complete bool
	// NetEstimate is receive + isk_in - give - isk_out; only when Complete.
	NetEstimate *money.Amount
}

// walk prices quantity units down the levels, each at its own price. It returns the units covered
// and their value; ok is false when the value does not fit.
func walk(levels []market.DepthLevel, quantity uint64) (covered uint64, value money.Price, ok bool) {
	left := quantity
	for _, l := range levels {
		if left == 0 {
			break
		}
		take := min(left, l.Volume)
		part, err := l.Price.Total(take)
		if err != nil {
			return 0, money.Price{}, false
		}
		if value, err = value.Add(part); err != nil {
			return 0, money.Price{}, false
		}
		left -= take
	}
	return quantity - left, value, true
}

func unpriced(in LineInput, basis Basis, status LineStatus) AppraisedLine {
	return AppraisedLine{Type: in.Type, Quantity: in.Quantity, Side: in.Side, Basis: basis, Status: status}
}

// AppraiseLine prices one line from the quote of its location: bids for items received, asks for
// items given. Anything that cannot be priced honestly is named, never turned into zero.
func AppraiseLine(in LineInput, q market.DepthQuote) AppraisedLine {
	basis := Ask
	if in.Side == Receive {
		basis = Bid
	}
	if in.Kind != Stack {
		return unpriced(in, basis, Unpriced)
	}
	switch q.State {
	case market.UnknownLocation:
		return unpriced(in, basis, UnknownLocation)
	case market.NotCollected:
		return unpriced(in, basis, NotCollected)
	}
	line := unpriced(in, basis, Stale)
	line.ObservedAt = q.ObservedAt
	if q.Freshness.Kind != market.Fresh {
		return line
	}
	levels, truncated := q.Asks, q.AsksTruncated
	if basis == Bid {
		levels, truncated = q.Bids, q.BidsTruncated
	}
	if len(levels) == 0 || in.Quantity == 0 {
		line.Status = NoOrders
		return line
	}
	covered, value, ok := walk(levels, in.Quantity)
	if !ok {
		line.Status = Unpriced
		return line
	}
	line.PricedQuantity, line.Value = covered, value
	if covered == in.Quantity {
		line.Status = Priced
	} else {
		line.Status, line.LadderCut = Partial, truncated
	}
	return line
}

// Appraise combines lines. The net estimate needs every line fully priced and every sum to fit.
func Appraise(lines []PricedLine, iskIn, iskOut money.Price) Appraisal {
	out := Appraisal{Lines: make([]AppraisedLine, 0, len(lines)), IskIn: iskIn, IskOut: iskOut}
	var receive, give money.Price
	receiveOK, giveOK, allPriced := true, true, len(lines) > 0
	for _, l := range lines {
		a := AppraiseLine(l.Input, l.Quote)
		out.Lines = append(out.Lines, a)
		allPriced = allPriced && a.Status == Priced
		var err error
		if a.Side == Receive {
			if receive, err = receive.Add(a.Value); err != nil {
				receiveOK = false
			}
		} else if give, err = give.Add(a.Value); err != nil {
			giveOK = false
		}
	}
	if receiveOK {
		out.ReceiveLiquidation = receive
	}
	if giveOK {
		out.GiveReplacement = give
	}
	if !allPriced || !receiveOK || !giveOK {
		return out
	}
	net, err := receive.AsAmount().Add(iskIn.AsAmount())
	if err == nil {
		net, err = net.Sub(give.AsAmount())
	}
	if err == nil {
		net, err = net.Sub(iskOut.AsAmount())
	}
	if err != nil {
		return out
	}
	out.NetEstimate, out.Complete = &net, true
	return out
}
