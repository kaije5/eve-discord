package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

// Failures of the stock console and the snapshot store that a caller maps to an answer. A request
// the caller can fix is a *domain.InvalidError.
var (
	// ErrNotFound is a missing entry or one of another workspace; the two are indistinguishable.
	ErrNotFound = errors.New("inventory: not found")
	// ErrConflict is an entry that changed since the caller read it, or one that already exists.
	ErrConflict = errors.New("inventory: the entry changed or already exists")
	// ErrUnavailable is a storage or catalog failure the caller may retry later.
	ErrUnavailable = errors.New("inventory: temporarily unavailable")
)

// ManualEntry is a quantity the owner entered by hand at a place: one per workspace, place and type.
type ManualEntry struct {
	ID         string
	LocationID uint64
	TypeID     id.Type
	Quantity   uint64
	// Author is who made the latest change (web, discord).
	Author    string
	CreatedAt clock.Millis
	UpdatedAt clock.Millis
	Version   uint64
}

// Floor is the quantity of a type the workspace keeps back.
type Floor struct {
	TypeID   id.Type
	Quantity uint64
}

// SnapshotMeta describes one character's latest complete snapshot.
type SnapshotMeta struct {
	Character      id.Character
	ObservedAt     *clock.Millis
	CommittedAt    clock.Millis
	SkippedInvalid uint32
}

// Stock is one consistent read of everything the overview needs: stock, holds, floors and names all
// come from the same database state, so eligible and available never disagree.
type Stock struct {
	Current, Previous []domain.CharacterGroup
	// Snapshots has one entry per character with a latest snapshot; HasPrevious says which of them
	// has an earlier one to compare with.
	Snapshots   []SnapshotMeta
	HasPrevious map[id.Character]bool
	Manual      []ManualEntry
	Floors      []Floor
	Aliases     map[uint64]string
	// States are the stock and holds of every group, by type, with the floor of each type.
	States       []domain.GroupState
	FloorsByType map[id.Type]uint64
}

// StockStore is what the console needs from storage. Every method names the workspace; nothing is
// readable or writable across workspaces. A write on a workspace that is gone is ErrNotFound.
type StockStore interface {
	Overview(ctx context.Context, ws id.Workspace) (Stock, error)
	AddManual(ctx context.Context, ws id.Workspace, e ManualEntry) (ManualEntry, error)
	UpdateManual(ctx context.Context, ws id.Workspace, stockID string, quantity, expectedVersion uint64, author string, now clock.Millis) (ManualEntry, error)
	DeleteManual(ctx context.Context, ws id.Workspace, stockID string, expectedVersion uint64) error
	SetAlias(ctx context.Context, ws id.Workspace, location uint64, alias string, now clock.Millis) error
	ClearAlias(ctx context.Context, ws id.Workspace, location uint64) error
	// SetFloor stores the floor of a type; zero clears it.
	SetFloor(ctx context.Context, ws id.Workspace, t id.Type, quantity uint64, now clock.Millis) error
	Aliases(ctx context.Context, ws id.Workspace) (map[uint64]string, error)
}

// Catalog names items and NPC stations from the imported static data. It never calls ESI.
type Catalog interface {
	ItemName(ctx context.Context, t id.Type) (name string, found bool, err error)
	// StationName is the name of an NPC station; found is false for structures and unknown ids.
	StationName(ctx context.Context, station uint64) (name string, found bool, err error)
	// Volume is the unpacked volume of one unit in micro cubic metres; known is false when the
	// static data has none (packaged volumes are not guessed).
	Volume(ctx context.Context, t id.Type) (micro uint64, known bool, err error)
}

// TypeCategories answers the SDE category of item types. A type with no stored category is absent
// from the answer: unknown is never guessed usable.
type TypeCategories interface {
	Categories(ctx context.Context, types []id.Type) (map[id.Type]uint32, error)
}

// SnapshotCommit is one complete asset sync, ready to publish.
type SnapshotCommit struct {
	Workspace      id.Workspace
	Character      id.Character
	ObservedAt     *clock.Millis
	Now            clock.Millis
	SkippedInvalid uint32
	Groups         []domain.StockGroup
}

// SnapshotStore keeps the aggregates of synced assets: the latest and the previous complete snapshot
// of each character.
type SnapshotStore interface {
	// Commit publishes a snapshot in one transaction: the latest becomes the previous one, the one
	// before it goes. ErrWorkspaceGone when the workspace was deleted meanwhile.
	Commit(ctx context.Context, c SnapshotCommit) error
	// LatestObservation is when the character's latest snapshot was observed: ESI's own generation
	// time when it sent one, else the commit time.
	LatestObservation(ctx context.Context, ws id.Workspace, ch id.Character) (at clock.Millis, found bool, err error)
	// PurgeCharacter deletes the character's snapshots only (a grant was disconnected).
	PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error
	// RemoveCharacter deletes the character's snapshots and reservations (it left the workspace).
	RemoveCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error
	// EraseWorkspace deletes everything the workspace has here and returns the rows removed.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}
