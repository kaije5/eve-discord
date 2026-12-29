// Package domain holds the pure trip rules of logistics (ADR 0032): what fits a hold, what a hold
// accepts, how old an exit report is and where a trip stands. No I/O and no clock: callers pass the
// time in. The rules are shared with the Rust reference through contracts/cases/logistics-rules.
package domain

import (
	"math"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Leg is one of the two directions of a round trip. Capacity is counted per leg: the same hold
// carries one load out and another back.
type Leg string

const (
	Outbound Leg = "outbound"
	Return   Leg = "return"
)

// ParseLeg reads the wire name of a leg.
func ParseLeg(s string) (Leg, bool) {
	switch Leg(s) {
	case Outbound, Return:
		return Leg(s), true
	}
	return "", false
}

// Phase is where a trip stands. It is derived from the lines, never stored, so it cannot disagree
// with them. The values are the wire names of the web API.
type Phase string

const (
	Draft              Phase = "draft"
	Allocated          Phase = "allocated"
	PartiallyPickedUp  Phase = "partially_picked_up"
	InTransit          Phase = "in_transit"
	PartiallyDelivered Phase = "partially_delivered"
	Reconciled         Phase = "reconciled"
	Cancelled          Phase = "cancelled"
)

// ExitState is the age of the pilot's exit report against the configured limit.
type ExitState string

const (
	Fresh ExitState = "fresh"
	Stale ExitState = "stale"
)

// RouteNote is what the pilot entered for one leg. A nil number is unknown; it is never zero.
type RouteNote struct {
	GateJumps         *uint32
	WormholeCrossings *uint32
}

// LineState is the quantities of one line as the phase and custody rules need them. Every
// quantity is a cumulative total: Collected of Quantity, and of the collected units Delivered,
// Returned and Lost.
type LineState struct {
	Leg                                  Leg
	Quantity                             uint64
	Allocated                            bool
	Collected, Delivered, Returned, Lost uint64
}

func sat(a, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return math.MaxUint64
}

// Resolved is the collected units that are delivered, returned or lost.
func (l LineState) Resolved() uint64 { return sat(sat(l.Delivered, l.Returned), l.Lost) }

// Fit is how many whole units of unitVolume fit the space left in a hold. known is false when the
// unit volume is zero: a volume of zero is unknown, never "fits without limit".
func Fit(capacity, used, unitVolume uint64) (units uint64, known bool) {
	if unitVolume == 0 {
		return 0, false
	}
	if used >= capacity {
		return 0, true
	}
	return (capacity - used) / unitVolume, true
}

// HoldAccepts says whether a hold takes an item. A general hold takes any item; a specialised
// hold takes only the types on its list, so a gas hold is never assumed to carry anything else and
// an empty list accepts nothing.
func HoldAccepts(specialised bool, accepted []id.Type, t id.Type) bool {
	if !specialised {
		return true
	}
	for _, a := range accepted {
		if a == t {
			return true
		}
	}
	return false
}

// satSub is a-b, saturating at the ends of int64.
func satSub(a, b int64) int64 {
	d := a - b
	switch {
	case b < 0 && d < a:
		return math.MaxInt64
	case b > 0 && d > a:
		return math.MinInt64
	}
	return d
}

// ExitStateAt is Fresh while the report is no older than limit. A report dated after now (clock
// skew) is fresh: it is not evidence of age.
func ExitStateAt(reportedAt, now clock.Millis, limit time.Duration) ExitState {
	age := satSub(int64(now), int64(reportedAt))
	if age > 0 && limit >= 0 && uint64(age) > uint64(limit.Milliseconds()) {
		return Stale
	}
	return Fresh
}

// NeedsFreshExit is true when a recorded wormhole crossing is on either leg. An unknown number
// never blocks: only crossings the pilot recorded count.
func NeedsFreshExit(outbound, inbound RouteNote) bool {
	for _, n := range []RouteNote{outbound, inbound} {
		if n.WormholeCrossings != nil && *n.WormholeCrossings > 0 {
			return true
		}
	}
	return false
}

// CustodyOpen is true while collected units are neither delivered, returned nor lost.
func CustodyOpen(lines []LineState) bool {
	for _, l := range lines {
		if l.Collected > l.Resolved() {
			return true
		}
	}
	return false
}

// PhaseOf is where a trip stands. Once goods have moved the trip never goes back to draft, even
// if a line is added later.
func PhaseOf(cancelled bool, lines []LineState) Phase {
	if cancelled {
		return Cancelled
	}
	outboundReady := true
	var collected, planned, resolved uint64
	for _, l := range lines {
		if l.Leg == Outbound && !l.Allocated {
			outboundReady = false
		}
		collected = sat(collected, l.Collected)
		planned = sat(planned, l.Quantity)
		resolved = sat(resolved, l.Resolved())
	}
	switch {
	case len(lines) == 0 || (!outboundReady && collected == 0):
		return Draft
	case collected == 0:
		return Allocated
	case collected == planned && resolved == collected:
		return Reconciled
	case resolved > 0:
		return PartiallyDelivered
	case collected == planned:
		return InTransit
	}
	return PartiallyPickedUp
}
