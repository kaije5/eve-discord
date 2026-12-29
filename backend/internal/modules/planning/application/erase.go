package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is planning's part of account deletion (ADR 0025, ADR 0037). Planning keeps no credential
// and no data that belongs to a character, so removing a character needs no listener: a goal that
// names a removed character's stock simply finds none available, and the pilot edits or cancels
// it. The eraser works with the module switched off.
type Eraser struct{ store Store }

// NewEraser returns the eraser.
func NewEraser(store Store) *Eraser { return &Eraser{store: store} }

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "planning" }

// EraseWorkspace removes every planning row of the workspace and returns how many goals it
// removed. Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}
