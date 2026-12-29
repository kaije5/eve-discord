package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

// Reservations is the part of stock industry uses. It is defined here, by the consumer; the
// composition root adapts the inventory service to it and supplies the actor, so this package
// never imports inventory's module. Errors are the inventory kernel outcomes.
type Reservations interface {
	// Available is how many units of a group are free to reserve.
	Available(ctx context.Context, ws id.Workspace, g inventory.GroupKey) (uint64, error)
	Reserve(ctx context.Context, ws id.Workspace, req inventory.ReserveRequest) (id.Reservation, error)
	Release(ctx context.Context, ws id.Workspace, r id.Reservation) error
	Consume(ctx context.Context, ws id.Workspace, r id.Reservation) error
}

// IDs makes plan and blueprint identifiers.
type IDs interface{ Hex() string }

// Store is the persistence of blueprints and plans. Every method is scoped to a workspace and
// returns industry.ErrNotFound for a workspace that is gone, industry.ErrConflict for a lost
// guard, and a fault for storage failures.
type Store interface {
	InsertBlueprint(ctx context.Context, ws id.Workspace, blueprintID string, b industry.NewBlueprint, now clock.Millis) error
	Blueprint(ctx context.Context, ws id.Workspace, blueprintID string) (BlueprintRow, bool, error)
	Blueprints(ctx context.Context, ws id.Workspace) ([]BlueprintRow, error)

	// InsertPending stores a pending plan with its inputs if the blueprint is free and the runs
	// fit, deciding two racing plans one after the other.
	InsertPending(ctx context.Context, ws id.Workspace, planID string, p industry.NewPlan, inputs []domain.Need, now clock.Millis) error
	Plan(ctx context.Context, ws id.Workspace, planID string) (PlanRow, bool, error)
	// Plans lists the pilot's plans, newest first, without pending ones.
	Plans(ctx context.Context, ws id.Workspace) ([]PlanRow, error)
	MarkReserved(ctx context.Context, ws id.Workspace, planID string, held []Held, now clock.Millis) error
	DiscardPending(ctx context.Context, ws id.Workspace, planID string) error
	Cancel(ctx context.Context, ws id.Workspace, planID string, from []Phase, now clock.Millis) error
	Install(ctx context.Context, ws id.Workspace, planID string, expectedVersion uint64, endsAt, now clock.Millis) error
	Deliver(ctx context.Context, ws id.Workspace, planID string, quantity uint64, now clock.Millis) error
	SettleInput(ctx context.Context, ws id.Workspace, planID string, t id.Type) error
	// Unsettled lists plans that need work, ordered by plan id after `after`: installed,
	// delivered or cancelled with an input inventory was not told about, or pending since before
	// staleBefore.
	Unsettled(ctx context.Context, staleBefore clock.Millis, after string, limit int) ([]PlanRef, error)
}
