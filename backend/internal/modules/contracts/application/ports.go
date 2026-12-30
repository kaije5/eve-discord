package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

// ---- ports this module defines for the modules it consumes

// Depth is the order ladders of shared market data. It never calls ESI and never starts a
// collection: demand is declared through Demand.
type Depth interface {
	Depth(ctx context.Context, location uint64, t id.Type) (market.DepthQuote, error)
}

// Assets tells when a character's assets were last observed, as inventory knows it. found is
// false when the workspace has no snapshot of that character.
type Assets interface {
	Latest(ctx context.Context, ws id.Workspace, ch id.Character) (at clock.Millis, found bool, err error)
}

// Stock answers what a character could hand over of one item at one place.
type Stock interface {
	Available(ctx context.Context, a actor.Actor, g inventory.GroupKey) (inventory.Availability, error)
}

// Station is a named NPC station of the static data.
type Station struct {
	Name   string
	Region id.Region
}

// Catalog names items and stations. A name that is not known is not an error.
type Catalog interface {
	ItemName(ctx context.Context, t id.Type) (name string, found bool, err error)
	Station(ctx context.Context, stationID uint64) (name string, region id.Region, found bool, err error)
}

// Demand declares which markets this module needs collected. The whole set under a prefix is
// replaced in one call, so a refresh after any change is idempotent.
type Demand interface {
	ReplaceHolds(ctx context.Context, prefix string, holds []market.Hold) ([]string, error)
}

// Directory knows which Discord user a workspace belongs to. Nil without one.
type Directory interface {
	DiscordUser(ctx context.Context, ws id.Workspace) (*id.DiscordUser, error)
}

// Permission is whether a user may be sent notifications now.
type Permission uint8

const (
	NoConsent Permission = iota + 1
	Allowed
	Blocked
)

// BlockReason says why Discord refused a user permanently.
type BlockReason uint8

const (
	BlockedByUser BlockReason = iota + 1
	AppUninstalled
)

// Policy is what accounts knows about a user's notifications.
type Policy interface {
	Permission(ctx context.Context, user id.DiscordUser) (Permission, error)
	// Block records a permanent delivery failure.
	Block(ctx context.Context, user id.DiscordUser, reason BlockReason, at clock.Millis) error
}

// Sink sends one private message. A failure is a *notify.Failure.
type Sink interface {
	SendDirect(ctx context.Context, user id.DiscordUser, msg notify.DirectMessage) error
}

// Guard says whether a character may still be synced. It is checked right before the commit, so
// a grant revoked while ESI was being read does not bring its data back.
type Guard interface {
	Connected(ctx context.Context, ws id.Workspace, ch id.Character) (bool, error)
}

// RawContract is one ESI contract as read. The ESI adapter fills it; the source converts it.
type RawContract struct {
	ContractID      uint64
	Kind            string // ESI's type as sent
	Status          string // ESI's status as sent
	IssuerID        uint64
	AssigneeID      uint64
	AcceptorID      uint64
	ForCorporation  bool
	StartLocationID *uint64
	EndLocationID   *uint64
	Price, Reward   money.Price
	Collateral      money.Price
	// VolumeMicroM3 is cubic metres times a million.
	VolumeMicroM3  *uint64
	DaysToComplete *uint32
	Title          string
	IssuedAt       clock.Millis
	ExpiresAt      clock.Millis
	AcceptedAt     *clock.Millis
	CompletedAt    *clock.Millis
}

// RawItem is one item of a contract as ESI lists it.
type RawItem struct {
	Type     id.Type
	Quantity uint64
	// Included: the issuer puts the item in; otherwise the issuer asks for it.
	Included  bool
	Singleton bool
	// RawQuantity is ESI's raw_quantity: -1 a singleton, -2 a blueprint copy.
	RawQuantity *int64
}

// Fetched is one complete read of a character's contract list.
type Fetched struct {
	Contracts  []RawContract
	ObservedAt *clock.Millis
	// Expires is when ESI's cache of the list ends (the first page's Expires); nil when it did not say.
	Expires *clock.Millis
	// SkippedInvalid counts rows dropped for missing or malformed fields.
	SkippedInvalid uint32
}

// API is where contracts come from: one complete read or an error, never a part. The ESI adapter
// implements it. Errors are classified faults.
type API interface {
	Contracts(ctx context.Context, ch id.Character, token secret.Secret) (Fetched, error)
	// Items reads the items of one contract. found is false when ESI answers 404: the items are
	// not available to this character.
	Items(ctx context.Context, ch id.Character, contractID uint64, token secret.Secret) (items []RawItem, found bool, err error)
}

// ---- storage ports

// Store persists obligations and what removes them. Every method is one atomic operation; the
// store owns lock order and the retry of transactions the server aborts.
type Store interface {
	// CommitSync publishes one complete contract list in a single transaction. Replaying the same
	// list changes no row but the sighting time. ErrNotFound: no such workspace.
	CommitSync(ctx context.Context, c SyncCommit) (CommitReport, error)
	// ItemStates is the read state of the items of a character's imported exchanges, by contract.
	ItemStates(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]domain.ItemsState, error)
	// List reads every obligation of the workspace, soonest deadline first, as one snapshot.
	List(ctx context.Context, ws id.Workspace) ([]Obligation, error)
	// Get reads one obligation; nil when there is none in this workspace.
	Get(ctx context.Context, ws id.Workspace, id string) (*Obligation, error)
	Sources(ctx context.Context, ws id.Workspace) ([]SourceInfo, error)
	// WorkspaceIDs lists every workspace, including those whose last obligation was removed but
	// whose holds may need repair.
	WorkspaceIDs(ctx context.Context) ([]id.Workspace, error)
	// InsertManual adds a manual obligation and returns its id. The limit holds under races.
	// ErrNotFound: no such workspace. Invalid: the limit is reached.
	InsertManual(ctx context.Context, ws id.Workspace, m NewManual, author string, now clock.Millis) (string, error)
	// SetManualStatus settles, cancels or reopens a manual obligation, guarded by the version the
	// caller saw. Imported obligations cannot be changed here.
	SetManualStatus(ctx context.Context, ws id.Workspace, id string, status domain.Status, expectedVersion uint64, now clock.Millis) error
	DeleteManual(ctx context.Context, ws id.Workspace, id string, expectedVersion uint64) error
	// Acknowledge marks a settled obligation as reviewed at the version the player saw.
	Acknowledge(ctx context.Context, ws id.Workspace, id string, expectedVersion uint64, author string, now clock.Millis) error
	// PurgeCharacter removes a character's imported obligations and its source row. Manual
	// entries stay.
	PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) (uint64, error)
	// EraseWorkspace removes every row of the workspace and returns how many main rows.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// ReminderStore is the reminders' queue.
type ReminderStore interface {
	// Enqueue creates the pending reminders that are due: one per obligation and deadline, for the
	// tightest threshold the deadline has reached. Repeating the call creates nothing new.
	Enqueue(ctx context.Context, now clock.Millis) (uint64, error)
	// Claim takes up to limit pending reminders, oldest first, for the caller to send. A claim
	// is a lease; two runners never take the same reminder.
	Claim(ctx context.Context, limit int, now clock.Millis) ([]PendingReminder, error)
	// Release gives a claim back so the next run may take it.
	Release(ctx context.Context, reminder string) error
	// Resolve closes a pending reminder as sent or skipped. A closed reminder stays as it was.
	Resolve(ctx context.Context, reminder string, sent bool, now clock.Millis) error
}
