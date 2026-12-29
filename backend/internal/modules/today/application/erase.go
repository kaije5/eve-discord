package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// EraseStore removes a workspace's snoozes.
type EraseStore interface {
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// Eraser is Today's part of account deletion (ADR 0025, ADR 0039). Snoozes are workspace data;
// the eraser works whatever the switches say.
type Eraser struct{ store EraseStore }

// NewEraser returns the eraser.
func NewEraser(store EraseStore) *Eraser { return &Eraser{store: store} }

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "today" }

// EraseWorkspace removes every snooze of the workspace and returns how many.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}
