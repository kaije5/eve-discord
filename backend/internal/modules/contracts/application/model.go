// Package application holds the contracts use cases: the obligations console, the sync of a
// character's contracts, deadline reminders, the Today source, market demand and erasure. It owns
// the narrow interfaces it needs from storage, ESI, market data and inventory; adapters implement
// them. Nothing here moves goods or ISK, and nothing creates stock (ADR 0031).
package application

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

// NewItem is one item line of an obligation.
type NewItem struct {
	Type     id.Type
	Quantity uint64
	Side     domain.Side
	Kind     domain.ItemKind
}

// Evidence is one recorded fact about a contract: who accepted or completed it, and when.
type Evidence struct {
	Kind        domain.EvidenceKind
	Actor       uint64
	At          clock.Millis
	FirstSeenAt clock.Millis
}

// Imported is one ESI contract converted to the character's point of view.
type Imported struct {
	ContractID      uint64
	Kind            domain.Kind
	Role            domain.Role
	Status          domain.Status
	Title           string
	StartLocationID *uint64
	EndLocationID   *uint64
	IskIn, IskOut   money.Price
	Collateral      money.Price
	VolumeMicroM3   *uint64
	IssuedAt        clock.Millis
	ExpiresAt       clock.Millis
	AcceptedAt      *clock.Millis
	CompletedAt     *clock.Millis
	DaysToComplete  *uint32
	AcceptorID      uint64
	ItemsState      domain.ItemsState
	// Items is set only with ItemsKnown.
	Items []NewItem
}

// NewManual is a manual obligation from the character's point of view, already validated.
type NewManual struct {
	Kind            domain.Kind
	Title           string
	StartLocationID *uint64
	EndLocationID   *uint64
	IskIn, IskOut   money.Price
	Collateral      money.Price
	VolumeMicroM3   *uint64
	ExpiresAt       *clock.Millis
	// Items is empty for a courier: its contents stay sealed.
	Items []NewItem
}

// SyncCommit is one complete read of a character's contract list.
type SyncCommit struct {
	Workspace      id.Workspace
	Character      id.Character
	Now            clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	// SkippedOther counts corporation, unrelated and unsupported contracts that were left out.
	SkippedOther uint32
	Contracts    []Imported
}

// CommitReport says what one commit changed, for logs and tests.
type CommitReport struct {
	Inserted, Updated, Unchanged, Vanished, Pruned uint32
}

// Obligation is an obligation as stored.
type Obligation struct {
	ID              string
	Workspace       id.Workspace
	Origin          domain.Origin
	Character       *id.Character
	ContractID      *uint64
	Kind            domain.Kind
	Role            *domain.Role
	Status          domain.Status
	Title           string
	StartLocationID *uint64
	EndLocationID   *uint64
	IskIn, IskOut   money.Price
	Collateral      money.Price
	VolumeMicroM3   *uint64
	IssuedAt        *clock.Millis
	ExpiresAt       *clock.Millis
	AcceptedAt      *clock.Millis
	CompletedAt     *clock.Millis
	DaysToComplete  *uint32
	DeadlineAt      *clock.Millis
	ItemsState      domain.ItemsState
	Items           []NewItem
	Evidence        []Evidence
	EvidenceConflict,
	Vanished bool
	Version   uint64
	Author    string
	UpdatedAt clock.Millis
	LastSeen  *clock.Millis
	// AcknowledgedVersion is the version the player acknowledged, when they did.
	AcknowledgedVersion *uint64
}

// SourceInfo is the last complete import of a character.
type SourceInfo struct {
	Character      id.Character
	CommittedAt    clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	SkippedOther   uint32
}

// PendingReminder is a reminder claimed for sending, with the obligation as it is now.
type PendingReminder struct {
	ID        string
	Workspace id.Workspace
	Title     string
	// Deadline is the deadline the reminder was made for.
	Deadline  clock.Millis
	Threshold uint32 // seconds
	// CurrentDeadline is the current deadline while the obligation is still eligible for reminders.
	CurrentDeadline *clock.Millis
	Status          domain.Status
}
