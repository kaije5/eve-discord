// Package domain holds the pure planner rules (ADR 0037): how a need splits into stock, forecast
// and purchase, how goals compete for one pool, recipe cycles and the exportable surplus. No I/O
// and no clock. The rules are shared with the Rust reference through contracts/cases/planning-rules.
package domain

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// Policy is what the pilot wants done about the part of a requirement that stock does not cover.
// The values are the wire names.
type Policy string

const (
	// Wait uses what colonies are forecast to produce and buys only the rest.
	Wait Policy = "wait"
	// Buy buys everything stock does not cover and ignores forecasts.
	Buy Policy = "buy"
	// Build is supplied by a child goal that builds the part (ADR 0046). It has a fourth amount,
	// ToBuild, and never uses a forecast. ParsePolicy does not accept it yet: the planning
	// application layer and the web adapter take it in with the schema change (L03 T5).
	Build Policy = "build"
)

// ParsePolicy reads the wire name of a policy.
func ParsePolicy(s string) (Policy, bool) {
	switch Policy(s) {
	case Wait, Buy:
		return Policy(s), true
	}
	return "", false
}

// LineInput is one input of a goal as the rules see it.
type LineInput struct {
	LineNo   uint32
	TypeID   id.Type
	Quantity uint64
	Policy   Policy
	// Received is the units received through confirmed pickups and delivered trip lines.
	Received uint64
	// ReservedByPlan is the units the linked industry plan holds reserved for this input.
	ReservedByPlan uint64
	// Blocked: a committed pickup was missed; no forecast is used until the pilot replans.
	Blocked bool
}

// GoalInput is one goal as the rules see it.
type GoalInput struct {
	ID         string
	Source     inventory.Source
	LocationID uint64
	// Consumed: the linked job took its inputs, so nothing is needed and nothing is claimed.
	Consumed bool
	Lines    []LineInput
}

// Forecast is a forecast pool for one type: the amount and the earliest end of the forecasts in it.
type Forecast struct {
	Amount uint64
	Until  *clock.Millis
}

// Pools is what the goals of one workspace compete for. Goals claim from it in creation order.
type Pools struct {
	// Stock is the free stock per group (inventory's available).
	Stock    map[inventory.GroupKey]uint64
	Forecast map[id.Type]*Forecast
}

// NewPools returns empty pools.
func NewPools() *Pools {
	return &Pools{Stock: map[inventory.GroupKey]uint64{}, Forecast: map[id.Type]*Forecast{}}
}

// Position is how one line stands. The four amounts add up to the line's quantity; ToBuild is
// 0 for every line that is not a Build line.
type Position struct {
	LineNo          uint32
	NeededNow       uint64
	ExpectedLocally uint64
	StillToBuy      uint64
	ToBuild         uint64
	// DueAt is when the forecast used ends, if bounded: the pickup is due then.
	DueAt *clock.Millis
}

func satAdd(a, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return ^uint64(0)
}

func min(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func max(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

func satSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// Partition splits each line of the goal into stock, forecast, purchase and build and takes what
// it uses from the pools. NeededNow + ExpectedLocally + StillToBuy + ToBuild equals the quantity
// for every line of an unconsumed goal.
//
// Goods received but not yet in stock, and the same goods once stock shows them, would be counted
// twice by a sum; the larger of the two counts instead, which can only under-promise. The covered
// units are taken from the stock pool in both cases.
func Partition(pools *Pools, goal GoalInput) []Position {
	out := make([]Position, 0, len(goal.Lines))
	for _, line := range goal.Lines {
		if goal.Consumed {
			out = append(out, Position{LineNo: line.LineNo})
			continue
		}
		key := inventory.GroupKey{Source: goal.Source, LocationID: goal.LocationID, TypeID: line.TypeID}
		free := pools.Stock[key]
		inStock := satAdd(free, line.ReservedByPlan)
		covered := min(line.Quantity, max(line.Received, inStock))
		// Received goods that already show in stock are the same units: claim them from the pool
		// either way, so a later goal cannot count them again.
		claim := min(satSub(covered, line.ReservedByPlan), free)
		if _, ok := pools.Stock[key]; ok {
			pools.Stock[key] = satSub(pools.Stock[key], claim)
		}
		remaining := line.Quantity - covered
		p := Position{LineNo: line.LineNo, NeededNow: covered}
		if line.Policy == Build {
			// A child goal supplies the rest: it is neither forecast nor purchase.
			p.ToBuild = remaining
			out = append(out, p)
			continue
		}
		if f := pools.Forecast[line.TypeID]; f != nil && line.Policy == Wait && !line.Blocked && remaining > 0 {
			take := min(remaining, f.Amount)
			f.Amount -= take
			p.ExpectedLocally = take
			if take > 0 {
				p.DueAt = f.Until
			}
		}
		p.StillToBuy = remaining - p.ExpectedLocally
		out = append(out, p)
	}
	return out
}

// CreatesCycle is true when start can be reached again from its own inputs: a recipe cycle across
// goals. edges maps a product to the types its goal needs.
func CreatesCycle(edges map[id.Type][]id.Type, start id.Type) bool {
	seen := map[id.Type]bool{}
	stack := append([]id.Type(nil), edges[start]...)
	for len(stack) > 0 {
		t := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if t == start {
			return true
		}
		if !seen[t] {
			seen[t] = true
			stack = append(stack, edges[t]...)
		}
	}
	return false
}

// ExportLimit is the units of delivered surplus not yet exported. Output that is finished but not
// delivered (nil) counts as nothing.
func ExportLimit(delivered *uint64, units, exported uint64) uint64 {
	if delivered == nil {
		return 0
	}
	return satSub(satSub(*delivered, units), exported)
}
