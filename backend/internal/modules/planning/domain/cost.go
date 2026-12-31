package domain

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// The reasons a figure is unknown, partial or not fresh (L03 design 4.2). Wire names. The two
// install-cost reasons mirror the industry module's reasons so a figure can carry them through.
const (
	ReasonNoPrice           Reason = "no_price"
	ReasonPriceStale        Reason = "price_stale"
	ReasonLadderTooShort    Reason = "ladder_too_short"
	ReasonNoHub             Reason = "no_hub"
	ReasonTooLarge          Reason = "too_large"
	ReasonNoFacilityProfile Reason = "no_facility_profile"
	ReasonNoCostIndex       Reason = "no_cost_index"
)

// FigureState says how much of a cost is known.
type FigureState uint8

const (
	// Unknown: there is no total. An unknown figure is never zero.
	Unknown FigureState = iota + 1
	// Partial: the total is the priced part only; the rest could not be priced.
	Partial
	// Complete: the total is exact.
	Complete
)

func (s FigureState) String() string {
	switch s {
	case Unknown:
		return "unknown"
	case Partial:
		return "partial"
	case Complete:
		return "complete"
	}
	return "invalid"
}

// Figure is a cost in integer hundredths of ISK that may be unknown or only partly known. Fields
// are private so an unknown figure cannot be read as zero: Total answers only for a complete one.
type Figure struct {
	state    FigureState
	total    money.Price
	unpriced uint64
	fresh    bool
	reasons  []Reason
}

// CompleteFigure is an exact cost. fresh says that every price it rests on is Fresh; reasons carry
// any note such as price_stale.
func CompleteFigure(total money.Price, fresh bool, reasons ...Reason) Figure {
	return Figure{state: Complete, total: total, fresh: fresh, reasons: dedupe(reasons)}
}

// PartialFigure is the priced part of a cost and the units a ladder could not price.
func PartialFigure(priced money.Price, unpricedUnits uint64, fresh bool, reasons ...Reason) Figure {
	return Figure{state: Partial, total: priced, unpriced: unpricedUnits, fresh: fresh, reasons: dedupe(reasons)}
}

// UnknownFigure has no total and is never fresh.
func UnknownFigure(reasons ...Reason) Figure {
	return Figure{state: Unknown, reasons: dedupe(reasons)}
}

func (f Figure) State() FigureState { return f.state }

// Total is the exact cost; ok is false for a partial or unknown figure.
func (f Figure) Total() (money.Price, bool) { return f.total, f.state == Complete }

// Priced is the cost of what was priced; ok is false only for an unknown figure.
func (f Figure) Priced() (money.Price, bool) { return f.total, f.state != Unknown && f.state != 0 }

// Unpriced is the units a ladder could not price. It is meaningful for one ladder only.
func (f Figure) Unpriced() uint64 { return f.unpriced }

// Fresh is true when every price the figure rests on is Fresh against the market limit.
func (f Figure) Fresh() bool { return f.fresh }

func (f Figure) Reasons() []Reason { return append([]Reason(nil), f.reasons...) }

func dedupe(rs []Reason) []Reason {
	var out []Reason
	seen := map[Reason]bool{}
	for _, r := range rs {
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// plus adds a cost to the priced part, or becomes unknown (too_large) when it does not fit.
func (f Figure) plus(c money.Price) Figure {
	t, err := f.total.Add(c)
	if err != nil {
		return UnknownFigure(ReasonTooLarge)
	}
	f.total = t
	return f
}

// quoteUnusable is the figure of a quote that carries no prices, if it is one.
func quoteUnusable(q market.DepthQuote) (Figure, bool) {
	switch {
	case q.State == market.UnknownLocation:
		return UnknownFigure(ReasonNoHub), true
	case q.State != market.Quoted, q.Freshness.Kind != market.Fresh && q.Freshness.Kind != market.Stale:
		return UnknownFigure(ReasonNoPrice), true
	}
	return Figure{}, false
}

func sortedUsable(ls []market.DepthLevel, ascending bool) bool {
	for i, l := range ls {
		if l.Volume == 0 {
			return false
		}
		if i > 0 && ((ascending && l.Price.Hundredths() < ls[i-1].Price.Hundredths()) ||
			(!ascending && l.Price.Hundredths() > ls[i-1].Price.Hundredths())) {
			return false
		}
	}
	return len(ls) > 0
}

// PriceAsks is the cost of buying units by walking the ask ladder, cheapest level first. A ladder
// shorter than the units gives a partial figure with the unpriced units, never a price
// extrapolated at the last level. A quote with no usable prices is unknown, never zero.
func PriceAsks(q market.DepthQuote, units uint64) Figure {
	if f, bad := quoteUnusable(q); bad {
		return f
	}
	stale := q.Freshness.Kind == market.Stale
	if units == 0 {
		return CompleteFigure(money.Price{}, !stale)
	}
	if !sortedUsable(q.Asks, true) {
		return UnknownFigure(ReasonNoPrice)
	}
	var sum money.Price
	left := units
	for _, l := range q.Asks {
		take := l.Volume
		if take > left {
			take = left
		}
		part, err := l.Price.Total(take)
		if err != nil {
			return UnknownFigure(ReasonTooLarge)
		}
		if sum, err = sum.Add(part); err != nil {
			return UnknownFigure(ReasonTooLarge)
		}
		if left -= take; left == 0 {
			break
		}
	}
	var rs []Reason
	if left > 0 {
		rs = append(rs, ReasonLadderTooShort)
	}
	if stale {
		rs = append(rs, ReasonPriceStale)
	}
	if left > 0 {
		return PartialFigure(sum, left, !stale, rs...)
	}
	return CompleteFigure(sum, !stale, rs...)
}

// ValueStock values units that are already owned at the best bid of the valuation hub, what they
// would sell for, so an owned input is not counted as free.
func ValueStock(units uint64, q market.DepthQuote) Figure {
	if f, bad := quoteUnusable(q); bad {
		return f
	}
	stale := q.Freshness.Kind == market.Stale
	if units == 0 {
		return CompleteFigure(money.Price{}, !stale)
	}
	var best *money.Price
	for i := range q.Bids {
		if q.Bids[i].Volume > 0 && (best == nil || q.Bids[i].Price.Hundredths() > best.Hundredths()) {
			best = &q.Bids[i].Price
		}
	}
	if best == nil {
		return UnknownFigure(ReasonNoPrice)
	}
	total, err := best.Total(units)
	if err != nil {
		return UnknownFigure(ReasonTooLarge)
	}
	if stale {
		return CompleteFigure(total, false, ReasonPriceStale)
	}
	return CompleteFigure(total, true)
}

// Hauling is the optional cost of carrying goods to the build location: a rate in hundredths of
// ISK per cubic metre and the unit volume in millionths of a cubic metre.
type Hauling struct {
	UnitVolumeMicro uint64
	VolumeKnown     bool
	Rate            money.Opt[money.Price]
}

// Cost is the hauling of units. With no rate or an unknown volume it is not counted (counted is
// false and the total is not zero ISK, it is absent). The cost of one unit is rounded up, then
// multiplied. A product that does not fit is ErrTooLarge.
func (h Hauling) Cost(units uint64) (total money.Price, counted bool, err error) {
	rate, ok := h.Rate.Get()
	if !ok || !h.VolumeKnown {
		return money.Price{}, false, nil
	}
	perUnit, err := rate.MulDiv(h.UnitVolumeMicro, 1_000_000, money.Ceil)
	if err != nil {
		return money.Price{}, false, ErrTooLarge
	}
	if total, err = perUnit.Total(units); err != nil {
		return money.Price{}, false, ErrTooLarge
	}
	return total, true, nil
}

// HubOffer is what buying a node's quantity costs at one hub.
type HubOffer struct {
	Hub uint64
	// Buy is the ladder walk plus hauling for the units that were priced.
	Buy Figure
	// UnitsOffered is the units the collected ladder offers in all.
	UnitsOffered uint64
	// HaulingCounted is false when hauling was not added ("hauling not counted").
	HaulingCounted bool
	ObservedAt     *clock.Millis
	Freshness      market.Freshness
}

// QuoteHub prices units at one hub from its depth quote and adds hauling when it can be counted.
func QuoteHub(hub uint64, q market.DepthQuote, units uint64, h Hauling) HubOffer {
	out := HubOffer{Hub: hub, ObservedAt: q.ObservedAt, Freshness: q.Freshness}
	if q.State == market.Quoted {
		for _, l := range q.Asks {
			if out.UnitsOffered += l.Volume; out.UnitsOffered < l.Volume {
				out.UnitsOffered = ^uint64(0)
			}
		}
	}
	out.Buy = PriceAsks(q, units)
	if out.Buy.state == Unknown {
		return out
	}
	cost, counted, err := h.Cost(units - out.Buy.unpriced)
	if err != nil {
		out.Buy = UnknownFigure(ReasonTooLarge)
		return out
	}
	if counted {
		out.Buy = out.Buy.plus(cost)
		out.HaulingCounted = out.Buy.state != Unknown
	}
	return out
}

// Sum adds figures. Any unknown part makes the sum unknown; otherwise any partial part makes it
// partial; the sum is fresh only when every part is. An empty sum is a known zero. A sum carries
// no unpriced count, which only means something for one ladder.
func Sum(parts ...Figure) Figure {
	state, fresh := Complete, true
	var total money.Price
	var rs []Reason
	for _, p := range parts {
		rs = append(rs, p.reasons...)
		fresh = fresh && p.fresh
		switch p.state {
		case Unknown:
			state = Unknown
		case Partial:
			if state == Complete {
				state = Partial
			}
		}
		if p.state != Unknown {
			var err error
			if total, err = total.Add(p.total); err != nil {
				return UnknownFigure(ReasonTooLarge)
			}
		}
	}
	switch state {
	case Unknown:
		return UnknownFigure(rs...)
	case Partial:
		return PartialFigure(total, 0, fresh, rs...)
	}
	return CompleteFigure(total, fresh, rs...)
}

// BuildCost is the cost of building a node: the figures of its materials and its install cost.
// Materials are valued by the caller (a built material at its own build cost, owned stock with
// ValueStock, the rest at the cheapest hub). Job time is shown beside the cost and is not added.
func BuildCost(materials []Figure, install Figure) Figure {
	return Sum(append(append([]Figure(nil), materials...), install)...)
}

// Mark says which side is cheaper, when that can be said.
type Mark string

const (
	MarkNone  Mark = ""
	MarkBuild Mark = "build"
	MarkBuy   Mark = "buy"
)

// Side is the side of a comparison a block concerns.
type Side string

const (
	SideBuild Side = "build"
	SideBuy   Side = "buy"
)

// BlockWhy says why a figure was not ranked.
type BlockWhy string

const (
	BlockUnknown BlockWhy = "unknown"
	BlockPartial BlockWhy = "partial"
	BlockStale   BlockWhy = "stale"
	BlockNoHub   BlockWhy = "no_hub"
)

// Block names a figure that was not ranked. Hub is 0 for the build side or for no hub at all.
type Block struct {
	Side Side
	Hub  uint64
	Why  BlockWhy
}

// Verdict is the cheaper marker: Mark and the winning Hub (the cheapest usable hub, also when the
// mark is build), and every figure that was left out of the ranking.
type Verdict struct {
	Mark   Mark
	Hub    uint64
	Blocks []Block
}

func blockOf(f Figure) (BlockWhy, bool) {
	switch {
	case f.state == Complete && f.fresh:
		return "", false
	case f.state == Complete:
		return BlockStale, true
	case f.state == Partial:
		return BlockPartial, true
	}
	return BlockUnknown, true
}

// Compare marks the cheaper side. It needs a complete, fresh build figure and at least one complete,
// fresh hub figure; a stale, partial or unknown figure is never ranked and is reported in Blocks,
// build first, then hubs in the order given. Among usable hubs the lowest total wins and the first
// listed takes a tie. Build is marked only when strictly cheaper: a tie goes to buy, which commits
// no job slot.
func Compare(build Figure, hubs []HubOffer) Verdict {
	var v Verdict
	buildOK := true
	if why, blocked := blockOf(build); blocked {
		buildOK = false
		v.Blocks = append(v.Blocks, Block{Side: SideBuild, Why: why})
	}
	if len(hubs) == 0 {
		v.Blocks = append(v.Blocks, Block{Side: SideBuy, Why: BlockNoHub})
		return v
	}
	var best *HubOffer
	var bestTotal money.Price
	for i := range hubs {
		h := &hubs[i]
		if why, blocked := blockOf(h.Buy); blocked {
			v.Blocks = append(v.Blocks, Block{Side: SideBuy, Hub: h.Hub, Why: why})
			continue
		}
		if t, _ := h.Buy.Total(); best == nil || t.Hundredths() < bestTotal.Hundredths() {
			best, bestTotal = h, t
		}
	}
	if !buildOK || best == nil {
		return v
	}
	v.Hub = best.Hub
	if b, _ := build.Total(); b.Hundredths() < bestTotal.Hundredths() {
		v.Mark = MarkBuild
	} else {
		v.Mark = MarkBuy
	}
	return v
}

// Scale is the share num/den of a cost, rounded up so the shares of a cost never add up to less
// than it. An unknown figure stays unknown; a partial one keeps its state with the priced part
// scaled (the unpriced count belongs to one ladder and is dropped); a share that does not fit, or
// has a zero denominator, is unknown with too_large.
func (f Figure) Scale(num, den uint64) Figure {
	if f.state == Unknown || f.state == 0 {
		return f
	}
	if den == 0 {
		return UnknownFigure(ReasonTooLarge)
	}
	t, err := f.total.MulDiv(num, den, money.Ceil)
	if err != nil {
		return UnknownFigure(ReasonTooLarge)
	}
	out := f
	out.total, out.unpriced = t, 0
	out.reasons = append([]Reason(nil), f.reasons...)
	return out
}
