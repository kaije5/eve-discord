package application

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// The interfaces below are what the use cases need, declared by their consumer. Adapters
// implement them: PostgreSQL for the store, Redis for the short-lived state, EVE SSO for the
// identity and Discord for the sink.

// Store persists accounts. Its methods return the sentinel errors of the domain package
// (ErrCharacterOwnedByAnotherUser, ErrWorkspaceMergeRefused, ErrNeedsDiscordConfirmation,
// ErrOwnerMissing) for the refusals a rule produces and any other error for a storage failure.
type Store interface {
	// LinkCharacter links the verified character to user (ADR 0028). Idempotent for the same
	// user. A character in a workspace without Discord attaches the user to it when the user has
	// no workspace yet and is refused otherwise. A character owned by another Discord user is a
	// conflict, unless both owner claims are known and differ: the character changed accounts
	// and moves to this user.
	LinkCharacter(ctx context.Context, user id.DiscordUser, claim domain.IdentityClaim, now clock.Millis) (domain.LinkResult, error)
	// WebSignIn resolves a browser sign-in to a workspace: a new character creates one, a
	// matching owner opens the existing one, a changed owner moves the character to a new
	// workspace and a link without a recorded owner needs a Discord confirmation first.
	WebSignIn(ctx context.Context, claim domain.IdentityClaim, now clock.Millis) (domain.WebSignIn, error)
	// UnlinkAll removes every character link of user and records each removal; returns how many.
	UnlinkAll(ctx context.Context, user id.DiscordUser) (uint32, error)
	// DeleteUser deletes the user's characters, user row and workspace in one transaction and
	// returns the rows removed. Idempotent.
	DeleteUser(ctx context.Context, user id.DiscordUser) (uint64, error)
	Characters(ctx context.Context, user id.DiscordUser) ([]domain.LinkedCharacter, error)
	// User returns nil when the Discord user is unknown.
	User(ctx context.Context, user id.DiscordUser) (*domain.UserRecord, error)
	RecordConsent(ctx context.Context, user id.DiscordUser, now clock.Millis) error
	// RecordDelivery stores a delivery check unless a later one is already stored.
	RecordDelivery(ctx context.Context, user id.DiscordUser, state domain.DeliveryState, at clock.Millis) error
	DiscordWorkspace(ctx context.Context, user id.DiscordUser) (ws id.Workspace, found bool, err error)
	EnsureDiscordWorkspace(ctx context.Context, user id.DiscordUser, now clock.Millis) (id.Workspace, error)
	// Workspace returns nil when the workspace does not exist.
	Workspace(ctx context.Context, ws id.Workspace) (*domain.WorkspaceRecord, error)
	WorkspaceCharacters(ctx context.Context, ws id.Workspace) ([]domain.LinkedCharacter, error)
	PendingRemovals(ctx context.Context) ([]domain.Removal, error)
	ClearRemoval(ctx context.Context, r domain.Removal) error
	// CharacterOwner is the owner hash recorded for the character in the workspace: linked is
	// false when it is not there, owner is empty for a link made before owners were recorded.
	CharacterOwner(ctx context.Context, ws id.Workspace, c id.Character) (owner string, linked bool, err error)
	// ClaimTestSlot checks the cooldown and stamps the time in one transaction.
	ClaimTestSlot(ctx context.Context, user id.DiscordUser, now clock.Millis, cooldown time.Duration) (claimed bool, retryIn time.Duration, err error)
}

// OneTime holds short-lived values that may be read exactly once (OAuth state).
type OneTime interface {
	// Put stores value unless key exists; false means it existed.
	Put(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	// Take reads and deletes atomically: of any number of concurrent callers, one gets the value.
	Take(ctx context.Context, key string) (value string, found bool, err error)
}

// SessionRecord is what a browser session stands for. The token itself is never stored.
type SessionRecord struct {
	Workspace id.Workspace
	// ExpiresAt is the absolute end of the session; use does not extend it (ADR 0028).
	ExpiresAt clock.Millis
}

// Sessions stores browser sessions by the digest of their token. A failing store must make a
// caller deny, never allow.
type Sessions interface {
	Create(ctx context.Context, digest string, rec SessionRecord, ttl time.Duration) (bool, error)
	Get(ctx context.Context, digest string) (rec SessionRecord, found bool, err error)
	Revoke(ctx context.Context, digest string) error
	RevokeWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// Counter counts within a window that expires on its own.
type Counter interface {
	// Increment adds one and returns the new value; a new counter gets ttl, later increments never
	// extend it.
	Increment(ctx context.Context, key string, ttl time.Duration) (uint64, error)
}

// Identity is EVE SSO as the accounts module sees it.
type Identity interface {
	AuthorizeURL(ctx context.Context, state, challenge string) (string, error)
	// Exchange trades the code for a verified identity and keeps no token. An error is a
	// *fault.Error whose category says why.
	Exchange(ctx context.Context, code string, verifier secret.Secret) (domain.IdentityClaim, error)
}

// Secrets draws fresh unpredictable login values. Injected so tests are deterministic.
type Secrets interface {
	State() (string, error)
	// PKCE returns a verifier and its S256 challenge.
	PKCE() (verifier secret.Secret, challenge string, err error)
}

// Sink sends one private message.
type Sink interface {
	SendDirect(ctx context.Context, user id.DiscordUser, msg notify.DirectMessage) error
}

// AlertCounter counts a workspace's active alerts. An error means unknown, never zero.
type AlertCounter interface {
	ActiveAlerts(ctx context.Context, ws id.Workspace) (uint32, error)
}

// WorkspaceEraser removes what a module stores about a workspace. Idempotent; returns the rows
// removed. Modules that hold credentials implement it too.
type WorkspaceEraser interface {
	Module() string
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
}

// UserEraser removes what a module stores keyed by Discord user (alerts, until the web edits them).
type UserEraser interface {
	Module() string
	EraseUser(ctx context.Context, user id.DiscordUser) (uint64, error)
}

// RemovalListener is told after a character left a workspace (unlinked, sold or removed).
// Idempotent.
type RemovalListener interface {
	CharacterRemoved(ctx context.Context, ws id.Workspace, c id.Character) error
}

// NotificationPermission is whether a user may be sent notifications now.
type NotificationPermission uint8

const (
	NoConsent NotificationPermission = iota + 1
	Allowed
	Blocked
)
