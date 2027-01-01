package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is planning's part of account deletion (ADR 0025, ADR 0037). Planning keeps no credential
// and no data that belongs to a character, so removing a character needs no listener: a goal that
// names a removed character's stock simply finds none available, and the pilot edits or cancels
// it. The eraser works with the module switched off.
type Eraser struct {
	store Store
	// trees and holds are set once the market module exists; until then a deleted workspace has no
	// market holds to release.
	trees TreeStore
	holds interface {
		ReleaseTree(ctx context.Context, tree string) error
	}
	profit interface {
		Release(ctx context.Context, holder string) error
	}
}

// NewEraser returns the eraser.
func NewEraser(store Store) *Eraser { return &Eraser{store: store} }

// ReleaseTreeHolds makes the eraser release the market holds of the workspace's build trees before
// their rows go: a hold left behind would keep a market collected for nobody. Called at wiring.
func (e *Eraser) ReleaseTreeHolds(trees TreeStore, holds interface {
	ReleaseTree(ctx context.Context, tree string) error
}) {
	e.trees, e.holds = trees, holds
}

// ReleaseProfitHolds makes the eraser release the profit finder's market holder of the workspace
// before its rows go, for the same reason. Called at wiring.
func (e *Eraser) ReleaseProfitHolds(holds interface {
	Release(ctx context.Context, holder string) error
}) {
	e.profit = holds
}

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "planning" }

// EraseWorkspace removes every planning row of the workspace and returns how many goals it
// removed. Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	if e.trees != nil && e.holds != nil {
		rows, err := e.trees.Trees(ctx, ws)
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			if err := e.holds.ReleaseTree(ctx, row.ID); err != nil {
				return 0, Unavailable(err)
			}
		}
	}
	if e.profit != nil {
		if err := e.profit.Release(ctx, profitHolder(ws)); err != nil {
			return 0, Unavailable(err)
		}
	}
	return e.store.EraseWorkspace(ctx, ws)
}
