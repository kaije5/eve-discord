package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is colonies' part of deletion (ADR 0025, ADR 0028): the workspace eraser, the character
// removal listener and the grant purger.
type Eraser struct{ store Store }

// NewEraser returns the eraser.
func NewEraser(store Store) *Eraser { return &Eraser{store: store} }

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "colonies" }

// EraseWorkspace removes every row of the workspace and returns how many. Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}

// CharacterRemoved removes everything of a removed character: layouts, reminders and the pickups
// recorded for it. (A revoked grant, by contrast, keeps confirmed pickups: see Purge.)
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, c id.Character) error {
	return e.store.PurgeRemovedCharacter(ctx, ws, c)
}

// Name names the purger for grants.
func (*Eraser) Name() string { return "colonies" }

// Purge removes the imported colonies of a character whose grant lost the colonies feature.
// Confirmed pickups stay: they are the pilot's own record and cannot be derived again.
func (e *Eraser) Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	for _, f := range features {
		if f == Feature {
			return e.store.PurgeCharacter(ctx, ws, ch)
		}
	}
	return nil
}
