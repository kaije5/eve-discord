package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Eraser is industry's part of deletion (ADR 0025, ADR 0028): the workspace eraser, the character
// removal listener and the grant purger. It works whether or not the module is switched on.
type Eraser struct{ store FillStore }

// NewEraser returns the eraser.
func NewEraser(store FillStore) *Eraser { return &Eraser{store: store} }

// Module names this module in account deletion reports.
func (*Eraser) Module() string { return "industry" }

// EraseWorkspace removes every industry row of the workspace and returns how many. Idempotent.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return e.store.EraseWorkspace(ctx, ws)
}

// CharacterRemoved handles a removed character. Inventory deletes the character's reservations, so
// a plan that still only holds them has nothing behind it: it is cancelled and its inputs count as
// settled. An installed job is a fact in the game and stays. Blueprints keep their entry but lose
// the owner link; the character's observations are deleted.
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, c id.Character) error {
	return e.store.PurgeRemovedCharacter(ctx, ws, c)
}

// Name names the purger for grants.
func (*Eraser) Name() string { return "industry" }

// Purge removes the observations of a character whose grant lost an industry feature. Profiles and
// blueprints already adopted into plans stay.
func (e *Eraser) Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	var sources []ObsSource
	for _, f := range features {
		switch f {
		case IndustryFeature:
			sources = append(sources, ObsBlueprints, ObsJobs)
		case SkillsFeature:
			sources = append(sources, ObsSkills, ObsStandings)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	_, err := e.store.PurgeCharacterSources(ctx, ws, ch, sources)
	return err
}
