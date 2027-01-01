package application

import (
	"context"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

// Sealed is an encrypted credential: which key sealed it and nonce||ciphertext||tag.
type Sealed struct {
	KeyID string
	Bytes []byte
}

// Binding is what a ciphertext is bound to, so a stored value cannot be moved to another row.
type Binding struct {
	Grant     id.Grant
	Workspace id.Workspace
	Character id.Character
}

// Errors of the vault. Anything but success leaves the row as it was.
var (
	// ErrLegacyKey: the row was sealed by the Rust backend. Go never opens it; the user consents again.
	ErrLegacyKey = errors.New("vault: credential was sealed by another backend")
	// ErrUnknownKey: the key that sealed the row is not configured. Fail closed.
	ErrUnknownKey = errors.New("vault: the sealing key is not configured")
	// ErrCorrupt: authentication failed or the value is malformed.
	ErrCorrupt = errors.New("vault: credential does not authenticate")
)

// Vault seals and opens refresh tokens (ADR 0029).
type Vault interface {
	Seal(plain secret.Secret, b Binding) (Sealed, error)
	Open(s Sealed, b Binding) (secret.Secret, error)
	// CurrentKeyID names the key new credentials are sealed with.
	CurrentKeyID() string
}

// NewGrant is a consent to store.
type NewGrant struct {
	ID        id.Grant
	Workspace id.Workspace
	Character id.Character
	OwnerHash string
	Scopes    []string
	Features  []string
	Sealed    Sealed
	Now       clock.Millis
}

// Credential is a grant with its sealed refresh token. Only the grants module ever holds one.
type Credential struct {
	Grant  domain.Grant
	Sealed Sealed
}

// Purge is feature data still to be removed for a character that left a workspace.
type Purge struct {
	Workspace id.Workspace
	Character id.Character
	Features  []string
	Seq       int64
}

// Store persists grants.
type Store interface {
	// Connect stores the consent for (workspace, character) as a grant with the id and credential
	// in g. An existing grant of that character is replaced in the same transaction and the new one
	// continues its generation (old + 1), so work scheduled for the old row sees a different id.
	// A purge the character owes is settled in the same transaction for the features the new grant
	// enables (its first sync replaces that data); a feature the replaced grant had and the new one
	// does not is owed a purge, because no sync will replace its data.
	// Previous is the replaced credential, so the caller can revoke it upstream. It fails with
	// domain.ErrNotFound unless the character is still linked to the workspace when the row is
	// written.
	Connect(ctx context.Context, g NewGrant) (granted domain.Grant, previous *Credential, err error)
	Grants(ctx context.Context, ws id.Workspace) ([]domain.Grant, error)
	// Credential reads one grant by id with its sealed token; nil when it does not exist.
	Credential(ctx context.Context, g id.Grant) (*Credential, error)
	// SaveRefresh replaces the credential only while the grant is still at expectedGen and active.
	SaveRefresh(ctx context.Context, g id.Grant, expectedGen int64, s Sealed, now clock.Millis) (bool, error)
	// MarkNeedsReauth does so only while the grant is still at expectedGen.
	MarkNeedsReauth(ctx context.Context, g id.Grant, expectedGen int64, now clock.Millis) (bool, error)
	// RemoveAt deletes a grant that EVE reported as belonging to another account or character, and
	// records the feature purge it owes, but only while the grant is still at the generation that was
	// read. The credential comes back for revocation; nil when the grant was replaced or removed meanwhile.
	RemoveAt(ctx context.Context, g domain.Grant) (*Credential, error)
	// Disconnect deletes the grant of one character and records the feature purge it owes, in one
	// transaction. The credential comes back so it can be revoked upstream; nil when none existed.
	Disconnect(ctx context.Context, ws id.Workspace, ch id.Character) (*Credential, error)
	// DisconnectWorkspace does so for every grant of a workspace.
	DisconnectWorkspace(ctx context.Context, ws id.Workspace) ([]Credential, error)
	// SettlePurge clears an owed purge unless it was recorded again since it was read.
	SettlePurge(ctx context.Context, p Purge) error
	// OwePurge records that the sources of features still have to purge the character, merged with
	// what is already owed. It is how a purge that failed after a late sync write is not forgotten.
	OwePurge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error
	// MaintenanceStore is the rotation of credentials and the purge sweep.
	MaintenanceStore
	// SyncRows reads the per-source sync state of the grants of a workspace, keyed by grant id.
	SyncRows(ctx context.Context, ws id.Workspace) (map[string][]SyncRow, error)
	// SyncRow reads the recorded state of one source of one grant; nil when it never ran.
	SyncRow(ctx context.Context, g id.Grant, source string) (*SyncRow, error)
	// RecordSync writes the outcome of a run only while the grant is still at expectedGen: it holds
	// the grant row while it writes, so a disconnect or reconnect either waits for it or makes it
	// report false. A false answer means nothing was written.
	RecordSync(ctx context.Context, g id.Grant, expectedGen int64, source string, o SyncOutcome) (bool, error)
	// DeferSync moves the next run of a source's schedule.
	DeferSync(ctx context.Context, g id.Grant, source string, next clock.Millis) error
}

// SyncOutcome is what one run of a source leaves in its sync state.
type SyncOutcome struct {
	Now clock.Millis
	// Complete moves last_complete_at; a failure keeps the time of the last complete data.
	Complete bool
	// State is one of domain.SyncOK and its siblings.
	State string
	// NextEligibleAt is when the source may run again; nil clears it.
	NextEligibleAt *clock.Millis
}

// SyncReport is what a source tells the runner about a run that succeeded. It is the same for every
// source (internal/kernel/grantsync): the runner never learns what a source stores.
type SyncReport = grantsync.Report

// SyncRow is one source's recorded sync state for a grant. Times are nil until they happen.
type SyncRow struct {
	Source         string
	LastCompleteAt *clock.Millis
	NextEligibleAt *clock.Millis
	State          string
}

// Characters answers what accounts knows about a workspace's characters.
type Characters interface {
	// Owner is the recorded owner hash of the character in the workspace; linked is false when it
	// is not there, owner is empty for a link made before owners were recorded.
	Owner(ctx context.Context, ws id.Workspace, ch id.Character) (owner string, linked bool, err error)
}

// ErrGrantRejected is a refresh token EVE no longer accepts.
var ErrGrantRejected = errors.New("sso: refresh token rejected")

// Tokens is what EVE returned for a consent or a refresh, after validation.
type Tokens struct {
	Character id.Character
	Name      string
	OwnerHash string
	Scopes    []string
	Access    secret.Secret
	Refresh   secret.Secret
	ExpiresAt clock.Millis
}

// SSO is EVE single sign-on as grants needs it.
type SSO interface {
	AuthorizeURL(ctx context.Context, state, challenge string, scopes []string) (string, error)
	Exchange(ctx context.Context, code string, verifier secret.Secret) (Tokens, error)
	// Refresh returns ErrGrantRejected (wrapped is fine) for invalid_grant.
	Refresh(ctx context.Context, refresh secret.Secret) (Tokens, error)
	Revoke(ctx context.Context, refresh secret.Secret) error
}

// Secrets draws fresh unpredictable values.
type Secrets interface {
	State() (string, error)
	PKCE() (verifier secret.Secret, challenge string, err error)
	Grant() (id.Grant, error)
}

// OneTime holds consent states: read once, short-lived.
type OneTime interface {
	Put(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	Take(ctx context.Context, key string) (string, bool, error)
}

// Lease is a held named lease.
type Lease interface {
	Release(ctx context.Context) error
}

// Leaser takes named leases, so only one worker refreshes a grant.
type Leaser interface {
	Acquire(ctx context.Context, name string, ttl time.Duration) (Lease, bool, error)
}

// Purger removes the data a feature imported for a character. Idempotent. It runs even when the
// feature's imports are switched off.
type Purger interface {
	Name() string
	Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error
}

// Source syncs one feature's data for one grant with a fresh access token. The actor is minted
// from the grant row, never from the job payload.
//
// A failure is classified by its fault category and nothing else: RateLimited carries the wait
// (fault.NewRateLimited) and is recorded as a cool-down, Authentication means ESI refused the access
// token and the player must connect again, TransientInfra and StaleData leave the source stale, any
// other category is an upstream error. A source that fails has written nothing.
type Source interface {
	Name() string
	Feature() string
	// Interval is how often the source runs; a run is never repeated before half of it has passed.
	Interval() time.Duration
	Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (SyncReport, error)
}
