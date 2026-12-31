package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ---- ports of the build tree (ADR 0046). The consumer defines them; internal/app adapts the
// providers, so planning imports no other module. Every one is a read, except HubPrices (market
// demand holders, the shared mechanism of ADR 0021) and the kernel trips port (one idempotent
// return line, on the pilot's confirmation).

// Recipes is the industry read of manufacturing recipes by product. A type nobody makes is absent
// from the answer. A recipe carries the pilot's best owned blueprint, if any; a copy with no runs
// left does not count as owned.
type Recipes interface {
	RecipesFor(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error)
}

// Materials is industry's exact material rule: the units of a material for a number of runs at a
// blueprint ME. Planning keeps no copy of the rounding. It reports domain.ErrTooLarge when the need
// does not fit.
type Materials interface {
	Need(base, runs uint64, me uint8) (uint64, error)
}

// FreeGroup is one stock group with units nobody holds: free units net of every reservation.
type FreeGroup struct {
	Key  inventory.GroupKey
	Free uint64
}

// StockGroups is the inventory read of free stock per type across every source and location of the
// actor's workspace. It cannot reserve or consume.
type StockGroups interface {
	FreeByType(ctx context.Context, a actor.Actor, types []id.Type) (map[id.Type][]FreeGroup, error)
}

// HubPrices is what planning uses of market data. HoldTree makes the holds of a tree exactly the
// markets of its hubs and types and may be repeated; ReleaseTree removes them. Planning never
// collects or polls. Ladder reads the collected ask and bid ladder of a type at a hub station.
type HubPrices interface {
	Ladder(ctx context.Context, station uint64, t id.Type) (market.DepthQuote, error)
	HoldTree(ctx context.Context, tree string, hubs []uint64, types []id.Type) error
	ReleaseTree(ctx context.Context, tree string) error
}

// TripLines is the kernel port of the one write planning makes into logistics.
type TripLines = trips.ReturnLines

// StationHit is an NPC station of the static data found by name.
type StationHit struct {
	ID   uint64
	Name string
}

// HubCatalog searches the NPC stations of the static data by name. The match may be loose (a
// "contains" search); planning keeps only the stations whose name starts with what it asked for.
type HubCatalog interface {
	FindStations(ctx context.Context, name string) ([]StationHit, error)
}
