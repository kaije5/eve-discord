package application

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
)

// ---- ports this module defines for the modules it consumes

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

// API is where a character's colonies come from: one complete read or an error, never a part.
// The ESI adapter implements it. Errors are classified faults.
type API interface {
	CharacterColonies(ctx context.Context, ch id.Character, token secret.Secret) (Fetched, error)
}

// Fetched is one complete read of a character's colonies.
type Fetched struct {
	Layouts []domain.Layout
	// Expires is when ESI's cache of the colony list ends; nil when it did not say.
	Expires *clock.Millis
}

// Guard says whether a character may still be synced. It is checked right before the commit, so
// a grant revoked while ESI was being read does not bring its data back.
type Guard interface {
	Connected(ctx context.Context, ws id.Workspace, ch id.Character) (bool, error)
}

// ---- storage ports

// NewPickup is a proposal to record.
type NewPickup struct {
	ID       string
	Type     id.Type
	Quantity uint64
	Now      clock.Millis
}

// Store persists layouts, pickups and what removes them. Every method is one atomic operation;
// the store owns lock order and the retry of transactions the server aborts.
type Store interface {
	// CommitLayouts replaces every colony of ch with layouts (one complete read, possibly none)
	// and reconciles the reminders in the same transaction. colonies.ErrNotFound: no such
	// workspace.
	CommitLayouts(ctx context.Context, ws id.Workspace, ch id.Character, layouts []domain.Layout, observedAt, now clock.Millis) error
	// Layouts reads every colony of the workspace as one snapshot, ordered by character and
	// planet.
	Layouts(ctx context.Context, ws id.Workspace) ([]StoredLayout, error)
	// InsertPickup records a proposal for a colony of ch under the workspace lock. decide sees the
	// stable layout and returns how the quantity is known, or an error that refuses the proposal.
	// colonies.ErrNotFound: the colony is not stored.
	InsertPickup(ctx context.Context, ws id.Workspace, ch id.Character, planet uint64, p NewPickup, decide func(StoredLayout) (colonies.Basis, error)) (Pickup, error)
	// ConfirmPickup moves a proposed pickup to confirmed in one conditional update. changed is
	// false when it was not proposed any more; the returned pickup is then what is stored.
	// colonies.ErrNotFound: no such pickup. colonies.ErrConflict: the key belongs to another one.
	ConfirmPickup(ctx context.Context, ws id.Workspace, pickup string, collected uint64, key string, now clock.Millis) (p Pickup, changed bool, err error)
	// Pickups lists the workspace's pickups, oldest proposal first.
	Pickups(ctx context.Context, ws id.Workspace) ([]Pickup, error)
	// PurgeCharacter removes layouts, observation and reminders of ch. Pickups stay.
	PurgeCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error
	// PurgeRemovedCharacter removes everything of ch, pickups included.
	PurgeRemovedCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error
	// EraseWorkspace removes every row of the workspace and returns how many.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// DueReminder is a reminder claimed for sending.
type DueReminder struct {
	ID         string
	Workspace  id.Workspace
	Expiry     clock.Millis
	Lead       time.Duration
	PlanetType string
}

// ReminderStore is the reminders' queue.
type ReminderStore interface {
	// Claim takes up to limit pending reminders whose lead window has begun and that still match
	// an extractor of the current layout, until `until`.
	Claim(ctx context.Context, now, until clock.Millis, limit int) ([]DueReminder, error)
	// StillCurrent is true while the reminder is pending and matches the stored extractor.
	StillCurrent(ctx context.Context, reminder string) (bool, error)
	// Close ends a pending reminder: sent, or closed unsent.
	Close(ctx context.Context, reminder string, sent bool, now clock.Millis) error
	// Release gives a claim back so the next run may take it.
	Release(ctx context.Context, reminder string) error
}

// IDs makes pickup identifiers (32 lowercase hex characters).
type IDs interface{ Hex() string }
