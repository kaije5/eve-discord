package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser removes the alert data of one user on account deletion (ADR 0025): every alert, crossing
// and notification record, and the alerts' market-demand holds.
//
// Step 1 marks the alerts deleted and raises their version, so an evaluation already in flight
// loses its guarded write and new evaluations skip them. Step 2 releases the holds; a failure
// leaves the rows, so a retry finds the holders again. Step 3 deletes the rows. Every step can be
// repeated.
type Eraser struct {
	store  EraseStore
	demand Demand
	clk    clock.Clock
}

// NewEraser returns the eraser.
func NewEraser(store EraseStore, demand Demand, clk clock.Clock) *Eraser {
	return &Eraser{store: store, demand: demand, clk: clk}
}

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "market-alerts" }

// EraseUser removes everything stored for user and returns the number of rows removed.
func (e *Eraser) EraseUser(ctx context.Context, user id.DiscordUser) (uint64, error) {
	keys, err := e.store.MarkOwnerDeleted(ctx, user, e.clk.Now())
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		if err := e.demand.Release(ctx, HolderKey(k)); err != nil {
			return 0, err
		}
	}
	return e.store.DeleteOwner(ctx, user)
}
