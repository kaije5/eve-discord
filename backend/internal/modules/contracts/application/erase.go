package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is contracts' part of deletion (ADR 0025, ADR 0028): the workspace eraser, the character
// removal listener and the grant purger. It also releases the market holds the obligations caused.
type Eraser struct {
	store     Store
	publisher *DemandPublisher
}

// NewEraser returns the eraser. A nil publisher holds no markets to release.
func NewEraser(store Store, publisher *DemandPublisher) *Eraser {
	return &Eraser{store: store, publisher: publisher}
}

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "contracts" }

// EraseWorkspace removes every row of the workspace, releases its market holds and returns how
// many rows it removed. Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	removed, err := e.store.EraseWorkspace(ctx, ws)
	if err != nil {
		return 0, err
	}
	if e.publisher != nil {
		if err := e.publisher.ReleaseAll(ctx, ws); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// CharacterRemoved removes a removed character's imports and recomputes the holds from what is
// left.
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, c id.Character) error {
	return e.purge(ctx, ws, c)
}

func (e *Eraser) purge(ctx context.Context, ws id.Workspace, c id.Character) error {
	if _, err := e.store.PurgeCharacter(ctx, ws, c); err != nil {
		return err
	}
	if e.publisher != nil {
		return e.publisher.Refresh(ctx, ws)
	}
	return nil
}

// Name names the purger for grants.
func (*Eraser) Name() string { return "contracts" }

// Purge removes the imported contracts of a character whose grant lost the contracts feature.
// Manual entries stay.
func (e *Eraser) Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	for _, f := range features {
		if f == Feature {
			return e.purge(ctx, ws, ch)
		}
	}
	return nil
}
