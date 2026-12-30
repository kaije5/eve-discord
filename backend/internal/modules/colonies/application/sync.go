package application

import (
	"context"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

const (
	// Feature is the grant feature this module reads.
	Feature = "colonies"
	// Scope is the one ESI scope it needs. Its name says "manage"; nothing here changes a colony.
	Scope = "esi-planets.manage_planets.v1"
	// SyncInterval is how often a character's colonies are read: ESI caches them for about ten
	// minutes, and extractor expiry is checked often enough for a reminder to rest on a recent
	// layout without hammering ESI.
	SyncInterval = 15 * time.Minute
)

// Source is colonies' sync source for the grants module: it reads one character's colonies and
// publishes them as one complete replacement. GET only.
type Source struct {
	api   API
	store Store
	guard Guard
	clk   clock.Clock
}

// NewSource returns the source.
func NewSource(api API, store Store, guard Guard, clk clock.Clock) *Source {
	return &Source{api: api, store: store, guard: guard, clk: clk}
}

func (*Source) Name() string    { return "colonies" }
func (*Source) Feature() string { return Feature }

// Interval is how often the grants scheduler runs this source for a connected character.
func (*Source) Interval() time.Duration { return SyncInterval }

// Sync reads, checks that the grant is still connected and commits. A failed or partial read
// commits nothing: the old layouts stay and go stale on their own. The check and the commit are
// two steps; a grant revoked in between is purged by its own purge, which waits on the same
// workspace lock as the commit, so the window is the time between them.
func (s *Source) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	fetched, err := s.api.CharacterColonies(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	observed := s.clk.Now()
	ok, err := s.guard.Connected(ctx, a.Workspace(), ch)
	if err != nil {
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "the grant could not be checked", err)
	}
	if !ok {
		return grantsync.Report{}, fault.New(fault.Authorization, "the character is no longer connected")
	}
	now := s.clk.Now()
	if err := s.store.CommitLayouts(ctx, a.Workspace(), ch, fetched.Layouts, observed, now); err != nil {
		if errors.Is(err, colonies.ErrNotFound) {
			return grantsync.Report{}, fault.New(fault.MissingData, "the workspace no longer exists")
		}
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "the colonies could not be saved", err)
	}
	return grantsync.Report{NextEligibleIn: grantsync.Until(fetched.Expires, now)}, nil
}
