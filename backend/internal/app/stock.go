// Package app is the composition root: the only place that knows every module. It constructs
// providers, hands each consumer only the capability it declared, and checks the pairs at build
// time. It adapts mismatched shapes and holds no business rules.
package app

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

// Compile-time checks: the concrete provider satisfies each consumer-owned interface.
var (
	_ logapp.Holds        = (*invapp.Service)(nil)
	_ logapp.Availability = (*invapp.Service)(nil)
)

// Stock wires inventory to its first consumers.
type Stock struct {
	Inventory *invapp.Service
	Allocator *logapp.Allocator
	// Reader is the read-only view handed to consumers that must not hold stock.
	Reader logapp.Availability
}

// NewStock builds the stock capabilities over a storage adapter.
func NewStock(store invapp.Store, c clock.Clock, ids id.Generator, reservationsEnabled bool) *Stock {
	inv := invapp.New(store, c, ids, invapp.Options{ReservationsEnabled: reservationsEnabled})
	return &Stock{Inventory: inv, Allocator: logapp.NewAllocator(inv), Reader: inv}
}
