// Package domain holds the inventory rules: what is available, and how a reservation may
// change state. Pure functions; time and storage are the caller's.
package domain

import (
	"math"
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// GroupState is what the store knows about one group at one moment.
type GroupState struct {
	Key inventory.GroupKey
	// Eligible is confirmed on-hand units that can be used.
	Eligible uint64
	// ObservedAt is when Eligible was observed.
	ObservedAt clock.Millis
	// ActiveReserved is units held by active reservations.
	ActiveReserved uint64
	// ConsumedPending is units of consumed reservations that the latest observation does not
	// postdate: the goods may still be counted in Eligible, so they stay deducted.
	ConsumedPending uint64
}

// Row is one group's computed availability.
type Row struct {
	Key          inventory.GroupKey
	Availability inventory.Availability
}

func satAdd(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// Compute returns the availability of every group of one item type. The workspace's protected
// floor for the type is taken from the groups with the most free units first (ties by key).
// Only the part of a reservation still represented in on-hand stock is deducted; the rest is
// reported as a deficit. Never below zero.
func Compute(states []GroupState, floor uint64) []Row {
	type work struct {
		key                         inventory.GroupKey
		eligible, reserved, free, d uint64
	}
	rows := make([]work, len(states))
	for i, s := range states {
		reserved := satAdd(s.ActiveReserved, s.ConsumedPending)
		represented := min(reserved, s.Eligible)
		rows[i] = work{s.Key, s.Eligible, reserved, s.Eligible - represented, reserved - represented}
	}
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		switch {
		case rows[a].free > rows[b].free:
			return -1
		case rows[a].free < rows[b].free:
			return 1
		}
		return rows[a].key.Compare(rows[b].key)
	})
	protected := make([]uint64, len(rows))
	remaining := floor
	for _, i := range order {
		take := min(remaining, rows[i].free)
		protected[i] = take
		remaining -= take
	}
	out := make([]Row, len(rows))
	for i, r := range rows {
		out[i] = Row{r.key, inventory.Availability{
			Eligible: r.eligible, Reserved: r.reserved, Floor: protected[i],
			Available: r.free - protected[i], Deficit: r.d,
		}}
	}
	return out
}
