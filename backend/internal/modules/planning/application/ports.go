package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ---- ports this module defines for the modules it consumes. Planning reads and never writes:
// it has no way to reserve, consume, buy or cancel anything of another module.

// Availability is the part of inventory planning uses: what is free in one stock group. It cannot
// reserve or consume; inventory's service satisfies it.
type Availability interface {
	Available(ctx context.Context, a actor.Actor, g inventory.GroupKey) (inventory.Availability, error)
}

// Forecasts is the colonies forecast of a workspace. A forecast is an estimate and never stock.
type Forecasts interface {
	Expected(ctx context.Context, ws id.Workspace) ([]colonies.ExpectedLine, error)
}

// Pickups is the pickups the pilot confirmed: the only colony quantity that counts as moved.
type Pickups interface {
	Collected(ctx context.Context, ws id.Workspace) ([]colonies.CollectedMovement, error)
}

// Plans is the industry overview: plan status, held inputs and delivered output.
type Plans interface {
	Overview(ctx context.Context, ws id.Workspace) (industry.Overview, error)
}

// Trips is the read-only view of delivered trip return lines whose reference starts with a prefix.
// The composition root adapts logistics to it.
type Trips interface {
	Delivered(ctx context.Context, a actor.Actor, prefix string) ([]DeliveredLine, error)
}

// ---- storage port

// Store persists goals. Every method is scoped to a workspace: another workspace's id answers
// ErrNotFound. Writes lock the workspace row and then the goal row, so a refresh, an edit and an
// export of one goal are decided one after the other; no transaction spans a call to another
// module. Errors that are not the module's own become ErrUnavailable.
type Store interface {
	// Snapshot reads every goal of the workspace, with lines, suggestions and receipts.
	Snapshot(ctx context.Context, ws id.Workspace) (Snapshot, error)
	InsertGoal(ctx context.Context, ws id.Workspace, g NewGoalRow, now clock.Millis) error
	// EditGoal replaces name, units and lines under the version guard. Open suggestions of a
	// changed or retired line are superseded; committed ones are never touched.
	EditGoal(ctx context.Context, ws id.Workspace, goal string, version uint64, name string, units uint64, lines []LineSpec, now clock.Millis) error
	// Replan closes a line's missed pickups as replanned, raises its revision, sets the policy and
	// supersedes its open suggestions.
	Replan(ctx context.Context, ws id.Workspace, goal string, version uint64, line uint32, p domain.Policy, now clock.Millis) error
	// SetPlan links an industry plan; one plan backs one goal.
	SetPlan(ctx context.Context, ws id.Workspace, goal string, version uint64, plan string, now clock.Millis) error
	// Cancel closes the goal and its open suggestions. Committed suggestions and receipts stay.
	Cancel(ctx context.Context, ws id.Workspace, goal string, version uint64, now clock.Millis) error
	// ApplyRefresh applies one refresh under the version the caller computed it from. A goal
	// edited meanwhile answers ErrConflict and nothing is written.
	ApplyRefresh(ctx context.Context, ws id.Workspace, goal string, version uint64, w RefreshWrite, now clock.Millis) error
	// CommitSuggestion moves an open suggestion to committed and returns its goal. Repeating it
	// answers the same goal; a suggestion in any other state is ErrConflict.
	CommitSuggestion(ctx context.Context, ws id.Workspace, suggestion string, now clock.Millis) (string, error)
	// RecordExport records an export of delivered surplus, at most the export limit in total. The
	// same key with the same quantity succeeds and records nothing; another quantity is ErrConflict.
	RecordExport(ctx context.Context, ws id.Workspace, goal string, quantity uint64, key string, now clock.Millis) error
	// EraseWorkspace removes every planning row of the workspace and returns the goals removed.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}
