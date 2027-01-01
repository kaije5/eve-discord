// Package domain holds the rules of scoped consent (ADR 0029) that need no storage: what a grant
// is, which features ask for which scopes, which states belong to a consent and how a consent can be
// refused. It knows no Discord, Redis, HTTP or SQL.
package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// StatePrefix starts every consent state; login states never do. The shared OAuth callback uses it
// to route a redirect to the grants module.
const StatePrefix = "g1."

// OwnsState reports whether an OAuth state started a consent.
func OwnsState(state string) bool {
	return strings.HasPrefix(state, StatePrefix) && len(state) > len(StatePrefix)
}

// Status is whether a grant can still be used.
type Status string

const (
	Active      Status = "active"
	NeedsReauth Status = "needs_reauth"
)

// The recorded state of one source of one grant (grants_sync_state.error_state).
const (
	SyncOK             = "ok"
	SyncStale          = "stale"
	SyncRateLimited    = "rate_limited"
	SyncReauthRequired = "reauth_required"
	SyncUpstreamError  = "upstream_error"
)

// Grant is one character's consent in one workspace. It never holds a credential.
type Grant struct {
	ID        id.Grant
	Workspace id.Workspace
	Character id.Character
	OwnerHash string
	Scopes    []string
	// Generation grows on every connect, disconnect and re-consent. Work that read the grant
	// earlier commits only if the generation is still the one it read.
	Generation int64
	Status     Status
	Features   []string
	CreatedAt  clock.Millis
	UpdatedAt  clock.Millis
}

// Feature is something a grant can enable and the ESI scopes it needs.
type Feature struct {
	Name   string
	Scopes []string
}

// Features is the set of features this build offers.
type Features struct{ by map[string][]string }

// NewFeatures validates the list: names are unique and every feature needs at least one scope.
func NewFeatures(list []Feature) (*Features, error) {
	f := &Features{by: map[string][]string{}}
	for _, x := range list {
		if x.Name == "" || len(x.Scopes) == 0 {
			return nil, errors.New("grants: a feature needs a name and at least one scope")
		}
		if _, dup := f.by[x.Name]; dup {
			return nil, fmt.Errorf("grants: feature %q is defined twice", x.Name)
		}
		f.by[x.Name] = append([]string(nil), x.Scopes...)
	}
	return f, nil
}

// Names lists the features, sorted.
func (f *Features) Names() []string {
	out := make([]string, 0, len(f.by))
	for n := range f.by {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Offers lists the features with their scopes, sorted by name.
func (f *Features) Offers() []Feature {
	out := make([]Feature, 0, len(f.by))
	for _, n := range f.Names() {
		out = append(out, Feature{Name: n, Scopes: append([]string(nil), f.by[n]...)})
	}
	return out
}

// ScopesFor is the sorted union of the scopes of the named features; false when the list is empty
// or names an unknown feature.
func (f *Features) ScopesFor(names []string) ([]string, bool) {
	if len(names) == 0 {
		return nil, false
	}
	seen := map[string]bool{}
	for _, n := range names {
		scopes, ok := f.by[n]
		if !ok {
			return nil, false
		}
		for _, s := range scopes {
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, true
}

// CoversScopes reports whether every wanted scope is among the granted ones.
func CoversScopes(granted, wanted []string) bool {
	have := map[string]bool{}
	for _, s := range granted {
		have[s] = true
	}
	for _, s := range wanted {
		if !have[s] {
			return false
		}
	}
	return true
}

// Rejection is a consent that cannot be accepted. Message is one of the fixed, user-safe
// sentences below; it never holds EVE's text.
type Rejection struct{ Message string }

func (r *Rejection) Error() string { return "grant rejected: " + r.Message }

// Rejected builds a Rejection.
func Rejected(message string) *Rejection { return &Rejection{Message: message} }

// The fixed sentences a user may be shown.
const (
	MsgExpired          = "This permission link has expired or was already used. Start again from the app."
	MsgSession          = "Finish this from the same browser you started in, signed in to the same workspace. Nothing was saved."
	MsgMismatch         = "EVE returned a different character or account than the one you chose. Nothing was saved."
	MsgScopes           = "EVE did not grant every permission that was requested. Nothing was saved."
	MsgCancelled        = "The permission request was cancelled. Nothing was saved."
	MsgUnknownFeature   = "That permission is not available."
	MsgOwnerUnconfirmed = "This character must be confirmed once with /eve-login in Discord before it can grant permissions."
	MsgDeclined         = "EVE did not accept this request. Start again from the app."
	MsgCharacterGone    = "That character is no longer linked to this workspace. Nothing was saved."
)

var (
	// ErrNotFound is a missing or foreign resource; the two are indistinguishable on purpose.
	ErrNotFound = errors.New("grants: not found")
	// ErrUnavailable is a storage or upstream failure the caller may retry later.
	ErrUnavailable = errors.New("grants: temporarily unavailable")
	// ErrNeedsReauth means the grant cannot produce a token until the user consents again.
	ErrNeedsReauth = errors.New("grants: the character must consent again")
	// ErrBusy means another worker holds the refresh of this grant; try again shortly.
	ErrBusy = errors.New("grants: a refresh of this grant is already running")
	// ErrStale means the grant changed (disconnected or re-consented) since the caller read it.
	ErrStale = errors.New("grants: the grant changed")
)
