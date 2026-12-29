package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is logistics' part of deletion (ADR 0025, ADR 0032): the workspace eraser and the
// character removal listener. It works with the module switched off.
type Eraser struct{ store Store }

// NewEraser returns the eraser.
func NewEraser(store Store) *Eraser { return &Eraser{store: store} }

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "logistics" }

// EraseWorkspace removes every trip row of the workspace and returns how many rows it removed.
// Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}

// CharacterRemoved drops the removed character's uncollected outbound lines (their reservations go
// with the character's stock) and keeps collected goods as custody.
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, c id.Character) error {
	return e.store.CharacterRemoved(ctx, ws, c)
}
