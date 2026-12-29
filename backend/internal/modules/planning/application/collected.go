package application

import (
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// collected is a confirmed pickup as the planner uses it.
type collected struct {
	PickupID    string
	Type        id.Type
	Quantity    uint64
	ConfirmedAt clock.Millis
}

func toCollected(in []colonies.CollectedMovement) []collected {
	out := make([]collected, len(in))
	for i, m := range in {
		out[i] = collected{PickupID: m.PickupID, Type: m.Type, Quantity: m.Quantity, ConfirmedAt: m.ConfirmedAt}
	}
	return out
}

// sortCollected orders pickups by confirmation time, then id, so the same pickups are claimed in
// the same order however they were listed.
func sortCollected(c []collected) {
	sort.Slice(c, func(i, j int) bool {
		if c[i].ConfirmedAt != c[j].ConfirmedAt {
			return c[i].ConfirmedAt < c[j].ConfirmedAt
		}
		return c[i].PickupID < c[j].PickupID
	})
}
