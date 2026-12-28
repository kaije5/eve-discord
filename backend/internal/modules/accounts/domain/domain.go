// Package domain holds the account rules that need no storage: what a workspace, a linked
// character and a delivery state are, which return targets are safe, which client address a
// rate limit counts and how each failure is told to the user. It knows no Discord, Redis,
// HTTP or SQL.
package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// LinkedCharacter is an EVE character that belongs to a workspace.
type LinkedCharacter struct {
	Character id.Character
	Name      string
	Primary   bool
	LinkedAt  clock.Millis
}

// DeliveryCode says why direct messages to a user stopped.
type DeliveryCode string

const (
	CodeAppUninstalled DeliveryCode = "app_uninstalled" // Discord 50278
	CodeBlocked        DeliveryCode = "blocked"         // Discord 50007
	CodeOther          DeliveryCode = "other"
)

type deliveryKind uint8

const (
	kindUnknown deliveryKind = iota
	kindOK
	kindNeedsAttention
)

// DeliveryState is what the last delivery check found. The zero value is "unknown".
type DeliveryState struct {
	kind deliveryKind
	code DeliveryCode
}

func DeliveryUnknown() DeliveryState { return DeliveryState{} }
func DeliveryOK() DeliveryState      { return DeliveryState{kind: kindOK} }
func NeedsAttention(c DeliveryCode) DeliveryState {
	return DeliveryState{kind: kindNeedsAttention, code: c}
}
func (s DeliveryState) IsOK() bool                 { return s.kind == kindOK }
func (s DeliveryState) IsBlocked() bool            { return s.kind == kindNeedsAttention }
func (s DeliveryState) Code() (DeliveryCode, bool) { return s.code, s.kind == kindNeedsAttention }

// Columns is the stored form: the state word and, for "needs_attention", the reason.
func (s DeliveryState) Columns() (state string, code *string) {
	switch s.kind {
	case kindOK:
		return "ok", nil
	case kindNeedsAttention:
		c := string(s.code)
		return "needs_attention", &c
	}
	return "unknown", nil
}

// DeliveryFromColumns reads the stored form. Anything it does not recognise is an error, so a
// corrupt row is never read as "delivery works".
func DeliveryFromColumns(state string, code *string) (DeliveryState, error) {
	switch state {
	case "unknown":
		return DeliveryUnknown(), nil
	case "ok":
		return DeliveryOK(), nil
	case "needs_attention":
		if code != nil {
			switch c := DeliveryCode(*code); c {
			case CodeAppUninstalled, CodeBlocked, CodeOther:
				return NeedsAttention(c), nil
			}
		}
	}
	return DeliveryState{}, errors.New("accounts: unknown delivery state in the database")
}

// UserRecord is a Discord user attached to a workspace.
type UserRecord struct {
	User      id.DiscordUser
	CreatedAt clock.Millis
	ConsentAt *clock.Millis
	Delivery  DeliveryState
	LastTest  *clock.Millis
}

// WorkspaceRecord is a personal workspace: the owner of a player's private data (ADR 0028).
type WorkspaceRecord struct {
	ID        id.Workspace
	CreatedAt clock.Millis
	// Discord is the attached Discord user, if any.
	Discord *id.DiscordUser
}

// IdentityClaim is an identity proven by EVE SSO.
type IdentityClaim struct {
	Character id.Character
	Name      string
	// OwnerHash is the SSO `owner` claim; it changes when the character moves to another
	// account. Empty when the token carried none.
	OwnerHash string
}

// LinkResult tells whether a Discord login linked a character or found it linked already.
type LinkResult uint8

const (
	Linked LinkResult = iota + 1
	AlreadyLinked
)

// WebSignInOutcome is how a browser sign-in resolved its workspace.
type WebSignInOutcome string

const (
	// NewWorkspace: the character was unknown, so a workspace was created for it.
	NewWorkspace WebSignInOutcome = "new_workspace"
	// Existing: the character and its owner matched an existing workspace.
	Existing WebSignInOutcome = "existing"
	// Transferred: the character changed accounts, left its old workspace and started a new one.
	Transferred WebSignInOutcome = "transferred"
)

// WebSignIn is the result of resolving a browser sign-in.
type WebSignIn struct {
	Workspace id.Workspace
	Outcome   WebSignInOutcome
	// Previous is the workspace a transferred character left.
	Previous *id.Workspace
}

// Removal is a character that left a workspace and whose removal hooks have not all run.
type Removal struct {
	Workspace id.Workspace
	Character id.Character
}

// DefaultReturn is where a browser lands when no safe return target was given.
const DefaultReturn = "/app/"

// SafeReturnTarget accepts a return target only as a local path inside /app. Anything else,
// including anything that could leave the origin or split a header, becomes DefaultReturn.
func SafeReturnTarget(raw string) string {
	if len(raw) == 0 || len(raw) > 200 || (raw != "/app" && !strings.HasPrefix(raw, "/app/")) {
		return DefaultReturn
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x21 || c > 0x7e || strings.IndexByte(`\%@?#`, c) >= 0 {
			return DefaultReturn
		}
	}
	if strings.Contains(raw, "//") {
		return DefaultReturn
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." || seg == "." {
			return DefaultReturn
		}
	}
	return raw
}

// ClientAddress is the address a request really came from, for rate limits only: never an
// identity or a credential. The peer is the default. X-Forwarded-For is read only when the peer
// is a trusted proxy, and then from the right: the nearest hop that is not a trusted proxy is
// the client, because entries to its left were supplied by the client itself.
func ClientAddress(peer netip.Addr, forwardedFor string, trusted []netip.Prefix) netip.Addr {
	peer = peer.Unmap()
	contains := func(a netip.Addr) bool {
		for _, p := range trusted {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}
	if !contains(peer) || strings.TrimSpace(forwardedFor) == "" {
		return peer
	}
	hops := strings.Split(forwardedFor, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return peer
		}
		hop = hop.Unmap()
		if !contains(hop) {
			return hop
		}
	}
	return peer
}

// RateLimitKey names the counter of an address: an IPv4 address itself, an IPv6 address by its
// /64 network, so one household cannot spend a thousand counters.
func RateLimitKey(a netip.Addr) string {
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return a.String()
	}
	return p.String()
}

// Error is an accounts failure. UserMessage is safe to show in Discord or on the callback page;
// Error() is for logs and holds no secret.
type Error struct {
	kind  string
	cat   fault.Category
	cause error
	retry time.Duration
	idCat fault.Category
}

func (e *Error) Error() string {
	if e.cause != nil {
		return e.kind + ": " + e.cause.Error()
	}
	return e.kind
}
func (e *Error) Unwrap() error { return e.cause }

// Is makes the sentinels comparable with errors.Is whatever their cause.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.kind == e.kind
}

func (e *Error) Category() fault.Category { return e.cat }

// RetryIn is the wait of a "too soon" failure.
func (e *Error) RetryIn() time.Duration { return e.retry }

func newErr(kind string, cat fault.Category) *Error { return &Error{kind: kind, cat: cat} }

var (
	ErrRateLimited                 = newErr("rate limited", fault.RateLimited)
	ErrInvalidOrExpiredLogin       = newErr("login state is unknown, expired or already used", fault.Authentication)
	ErrCharacterOwnedByAnotherUser = newErr("character is linked to another user", fault.Authorization)
	ErrWorkspaceMergeRefused       = newErr("character belongs to a web workspace that cannot be joined automatically", fault.Authorization)
	ErrNeedsDiscordConfirmation    = newErr("character must be confirmed through Discord before it can sign in on the web", fault.Authorization)
	ErrOwnerMissing                = newErr("identity token has no owner claim", fault.Authentication)
	ErrUnauthenticated             = newErr("no valid web session", fault.Authentication)
	ErrConsentRequired             = newErr("notification consent was not confirmed", fault.Validation)
	// ErrNotFound covers a missing resource and one that belongs to another workspace. The two are
	// deliberately indistinguishable.
	ErrNotFound = newErr("not found", fault.MissingData)
)

const tooSoonKind = "test notification requested too soon"

// TestTooSoon is the failure of a delivery test requested before its cooldown ended.
func TestTooSoon(retryIn time.Duration) *Error {
	e := newErr(tooSoonKind, fault.RateLimited)
	e.retry = retryIn
	return e
}

// Identity wraps a failure of the EVE SSO provider by its category.
func Identity(cat fault.Category) *Error {
	e := newErr("identity provider failed ("+cat.String()+")", cat)
	e.idCat = cat
	return e
}

// StoreFailure wraps a storage failure. The cause is for logs; the user is told nothing of it.
func StoreFailure(cause error) *Error {
	e := newErr("storage failure", fault.TransientInfra)
	e.cause = cause
	return e
}

// IsStore reports a storage failure.
func (e *Error) IsStore() bool { return e.kind == "storage failure" }

// HTTPStatus is the status the callback page and the JSON API use.
func (e *Error) HTTPStatus() int {
	switch {
	case e.Is(ErrInvalidOrExpiredLogin), e.Is(ErrConsentRequired):
		return 400
	case e.Is(ErrCharacterOwnedByAnotherUser), e.Is(ErrWorkspaceMergeRefused):
		return 409
	case e.Is(ErrNeedsDiscordConfirmation):
		return 403
	case e.Is(ErrOwnerMissing):
		return 400
	case e.Is(ErrUnauthenticated):
		return 401
	case e.cat == fault.RateLimited:
		return 429
	case e.idCat == fault.Authentication && e.idCat != 0:
		return 400
	case e.idCat != 0:
		return 502
	case e.Is(ErrNotFound):
		return 404
	}
	return 500
}

// UserMessage is an actionable sentence that exposes no internals.
func (e *Error) UserMessage() string {
	switch {
	case e.Is(ErrRateLimited):
		return "You are sending commands too quickly. Wait a minute and try again."
	case e.Is(ErrInvalidOrExpiredLogin):
		return "This login link has expired or was already used. Run /eve-login again to get a new one."
	case e.Is(ErrCharacterOwnedByAnotherUser):
		return "That EVE character is already linked to another Discord account. Ask its owner to run /eve-logout first, then try again."
	case e.Is(ErrWorkspaceMergeRefused):
		return "This character already has a web workspace, and your Discord account has its own data. They cannot be joined automatically. Sign in on the web with this character instead."
	case e.Is(ErrNeedsDiscordConfirmation):
		return "This character was linked before web sign-in existed. Run /eve-login in Discord once with it, then sign in on the web again."
	case e.Is(ErrOwnerMissing):
		return "EVE did not accept this login. Run /eve-login again to start over."
	case e.Is(ErrUnauthenticated):
		return "Sign in to continue."
	case e.Is(ErrConsentRequired):
		return "Confirm that you want private notifications before a test message is sent."
	case e.retry > 0 || e.kind == tooSoonKind:
		secs := int64((e.retry + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		return fmt.Sprintf("A test message was sent a moment ago. Try again in %d seconds.", secs)
	case e.idCat == fault.Authentication:
		return "EVE did not accept this login. Run /eve-login again to start over."
	case e.idCat != 0:
		return "EVE login is not available right now. Try /eve-login again in a few minutes."
	case e.Is(ErrNotFound):
		return "Nothing was found at this address."
	}
	return "Something went wrong on our side. Please try again in a moment."
}
