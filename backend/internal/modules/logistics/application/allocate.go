// Package application holds the logistics use cases that need stock. It is the first consumer
// of inventory and owns the narrow interface it needs: holds, with no way to read other
// workspaces or to change floors or observations.
package application

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// Holds is the part of inventory the allocator uses.
type Holds interface {
	Reserve(ctx context.Context, a actor.Actor, req inventory.ReserveRequest) (inventory.Reservation, error)
	Release(ctx context.Context, a actor.Actor, rid id.Reservation) error
}

// Line is one outbound trip line that needs stock. Revision is persisted by the trip store; it
// moves on only when the line's previous reservation was released.
type Line struct {
	ID       string
	Revision uint64
	Source   inventory.GroupKey
	Quantity uint64
}

// Held is a line with its active reservation and the revision that produced it.
type Held struct {
	Line        Line
	Reservation id.Reservation
	Revision    uint64
}

// maxRevisions bounds how often a line moves to a fresh key after its reservation was released.
const maxRevisions = 3

// ErrGaveUp means a line kept resolving to released reservations.
var ErrGaveUp = errors.New("logistics: could not obtain an active reservation for the line")

// Allocator reserves the stock of trip lines.
type Allocator struct{ holds Holds }

func NewAllocator(h Holds) *Allocator { return &Allocator{h} }

// Key is the persisted idempotency key of a line at a revision. A repeated call finds the same
// reservation; the allocator never mints a second key for the same revision.
func Key(trip, line string, revision uint64) string {
	return fmt.Sprintf("logistics:%s:%s:%d", trip, line, revision)
}

// Reserve holds every line in order and stops at the first that cannot be held. The holds made
// before the failure are returned with the error and are NOT given back: a caller that must keep
// the give-back durable (the trip service queues each release in its own transaction first) takes
// them from here. The failure is returned unchanged (errors.As finds *inventory.InsufficientError).
// Repeating a completed call changes nothing: a line's key finds its reservation again.
func (al *Allocator) Reserve(ctx context.Context, a actor.Actor, trip string, lines []Line) ([]Held, error) {
	var made []Held
	for _, line := range lines {
		h, err := al.hold(ctx, a, trip, line)
		if err != nil {
			return made, err
		}
		made = append(made, h)
	}
	return made, nil
}

// Allocate reserves every line, all or nothing: when one line cannot be held the holds made in
// this call are given back and the failure is returned unchanged (errors.As finds
// *inventory.InsufficientError). Repeating a completed call changes nothing.
func (al *Allocator) Allocate(ctx context.Context, a actor.Actor, trip string, lines []Line) ([]Held, error) {
	made, err := al.Reserve(ctx, a, trip, lines)
	if err != nil {
		// Give back with a fresh context: the caller may have been cancelled.
		ids := make([]id.Reservation, len(made))
		for i, m := range made {
			ids[i] = m.Reservation
		}
		if left := al.ReleaseAll(ctx, a, ids); len(left) > 0 {
			return nil, &CleanupError{Cause: err, Unreleased: left}
		}
		return nil, err
	}
	return made, nil
}

// releaseAttempts bounds how often one give-back is tried before it is reported.
const releaseAttempts = 3

// ReleaseAll gives back reservations, trying each a few times, and returns the ones that are
// still active. The caller keeps that list and calls ReleaseAll again later. It uses a context
// that survives the caller's cancellation.
func (al *Allocator) ReleaseAll(ctx context.Context, a actor.Actor, ids []id.Reservation) []id.Reservation {
	fresh := context.WithoutCancel(ctx)
	var left []id.Reservation
	for _, rid := range ids {
		var err error
		for i := 0; i < releaseAttempts; i++ {
			if err = al.holds.Release(fresh, a, rid); err == nil {
				break
			}
		}
		if err != nil {
			left = append(left, rid)
		}
	}
	return left
}

// CleanupError reports an allocation that failed and left reservations active because giving
// them back failed too. Cause is the allocation failure (errors.As still finds it); Unreleased
// must be kept and passed to ReleaseAll later or the stock stays reserved.
type CleanupError struct {
	Cause      error
	Unreleased []id.Reservation
}

func (e *CleanupError) Error() string {
	return fmt.Sprintf("%v; %d reservation(s) could not be released and need a retry", e.Cause, len(e.Unreleased))
}

func (e *CleanupError) Unwrap() error { return e.Cause }

func (al *Allocator) hold(ctx context.Context, a actor.Actor, trip string, line Line) (Held, error) {
	rev := line.Revision
	for {
		res, err := al.holds.Reserve(ctx, a, inventory.ReserveRequest{
			IdempotencyKey: Key(trip, line.ID, rev),
			OwnerRef:       fmt.Sprintf("trip:%s:line:%s", trip, line.ID),
			Group:          line.Source,
			Quantity:       line.Quantity,
		})
		if err != nil {
			return Held{}, err
		}
		if res.State == inventory.Active {
			return Held{Line: line, Reservation: res.ID, Revision: rev}, nil
		}
		rev++
		if rev-line.Revision > maxRevisions {
			return Held{}, ErrGaveUp
		}
	}
}

// Availability is the read-only part of inventory. A consumer that only asks "how much?"
// receives no way to reserve, release or consume.
type Availability interface {
	Available(ctx context.Context, a actor.Actor, g inventory.GroupKey) (inventory.Availability, error)
}

// Fit says whether quantity units of a group are available right now. It is advice: it never
// reserves, and the answer can change before a reservation is attempted.
type Fit struct {
	Group     inventory.GroupKey
	Available uint64
	Fits      bool
}

// Suggest checks candidate groups against a quantity using only the read capability.
func Suggest(ctx context.Context, stock Availability, a actor.Actor, quantity uint64, candidates []inventory.GroupKey) ([]Fit, error) {
	out := make([]Fit, 0, len(candidates))
	for _, g := range candidates {
		av, err := stock.Available(ctx, a, g)
		if err != nil {
			return nil, err
		}
		out = append(out, Fit{Group: g, Available: av.Available, Fits: av.Available >= quantity})
	}
	return out, nil
}
