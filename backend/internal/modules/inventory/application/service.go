// Package application holds the inventory use cases. The Store interface below is the smallest
// storage capability these use cases need; adapters implement it.
package application

import (
	"context"
	"errors"
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

// ErrWorkspaceGone is returned by a Store when the workspace no longer exists (erased).
var ErrWorkspaceGone = errors.New("inventory: workspace not found")

// Record is one stored reservation with the identity of the request that made it.
type Record struct {
	Reservation inventory.Reservation
	Key, Digest string
	OwnerRef    string
	CreatedAt   clock.Millis
	UpdatedAt   clock.Millis
}

// View is one consistent read of a workspace's stock, holds and floors.
type View interface {
	// Groups returns the state of every group of the item type and the workspace floor for it.
	Groups(typeID id.Type) ([]domain.GroupState, uint64, error)
}

// Tx is a serialised write of one workspace. Nothing it does is visible until Write returns nil.
type Tx interface {
	View
	ByKey(key string) (Record, bool)
	ByID(rid id.Reservation) (Record, bool)
	Insert(Record)
	SetState(rid id.Reservation, state inventory.State, at clock.Millis)
}

// Store is what the use cases need from storage. Write serialises writers of one workspace and
// reads see the holds of every earlier write. No network call may happen inside either callback.
type Store interface {
	Read(ctx context.Context, ws id.Workspace, fn func(View) error) error
	Write(ctx context.Context, ws id.Workspace, fn func(Tx) error) error
}

// Options configure a Service.
type Options struct {
	// ReservationsEnabled switches new holds on. Replays, release and consume work either way.
	ReservationsEnabled bool
}

// Service is the inventory provider: availability and reservations.
type Service struct {
	store Store
	clock clock.Clock
	ids   id.Generator
	opts  Options
}

func New(store Store, c clock.Clock, ids id.Generator, opts Options) *Service {
	return &Service{store, c, ids, opts}
}

// unavailableError reads as the safe text and matches ErrUnavailable; the cause is for logs.
type unavailableError struct{ cause error }

func (e *unavailableError) Error() string        { return inventory.ErrUnavailable.Error() }
func (e *unavailableError) Unwrap() error        { return e.cause }
func (e *unavailableError) Is(target error) bool { return target == inventory.ErrUnavailable }

func unavailable(err error) error { return &unavailableError{err} }

// settle turns a store failure into a caller-visible error. After a cancelled write the effect
// may have happened, so cancellation becomes an ambiguous outcome to resolve by replaying the
// same request identity.
func settle(err error) error {
	switch {
	case err == nil:
		return nil
	case fault.IsCancellation(err):
		return fault.Ambiguous(err)
	}
	return unavailable(err)
}

func find(rows []domain.Row, g inventory.GroupKey) inventory.Availability {
	for _, r := range rows {
		if r.Key.Compare(g) == 0 {
			return r.Availability
		}
	}
	return inventory.Availability{}
}

// Available reads eligible, reserved, floor, available and deficit of one group from one
// snapshot. It never promises a reservation.
func (s *Service) Available(ctx context.Context, a actor.Actor, g inventory.GroupKey) (inventory.Availability, error) {
	if err := ctx.Err(); err != nil {
		return inventory.Availability{}, err
	}
	var out inventory.Availability
	err := s.store.Read(ctx, a.Workspace(), func(v View) error {
		states, floor, err := v.Groups(g.TypeID)
		if err != nil {
			return err
		}
		out = find(domain.Compute(states, floor), g)
		return nil
	})
	switch {
	case errors.Is(err, ErrWorkspaceGone):
		return inventory.Availability{}, nil
	case err != nil && fault.IsCancellation(err):
		return inventory.Availability{}, err
	case err != nil:
		return inventory.Availability{}, unavailable(err)
	}
	return out, nil
}

// FreeGroup is one stock group with units nobody holds: Free is Availability.Available of the
// group, net of every active reservation, consumed units not yet seen gone, and the floor.
type FreeGroup struct {
	Key  inventory.GroupKey
	Free uint64
}

// FreeByType lists, for each asked item type, the groups with free units across every source and
// location of the actor's workspace, in group order. All types are read from one snapshot, so the
// answer never mixes two states. A group with no free unit, a type with no such group and a
// workspace that is gone are absent from the answer. It never reserves anything.
func (s *Service) FreeByType(ctx context.Context, a actor.Actor, types []id.Type) (map[id.Type][]FreeGroup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(map[id.Type][]FreeGroup)
	err := s.store.Read(ctx, a.Workspace(), func(v View) error {
		for _, t := range types {
			if _, done := out[t]; done {
				continue
			}
			states, floor, err := v.Groups(t)
			if err != nil {
				return err
			}
			rows := domain.Compute(states, floor)
			slices.SortFunc(rows, func(x, y domain.Row) int { return x.Key.Compare(y.Key) })
			var groups []FreeGroup
			for _, r := range rows {
				if r.Availability.Available > 0 {
					groups = append(groups, FreeGroup{r.Key, r.Availability.Available})
				}
			}
			out[t] = groups
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrWorkspaceGone):
		return map[id.Type][]FreeGroup{}, nil
	case err != nil && fault.IsCancellation(err):
		return nil, err
	case err != nil:
		return nil, unavailable(err)
	}
	for t, g := range out {
		if len(g) == 0 {
			delete(out, t)
		}
	}
	return out, nil
}

// Reserve holds stock atomically. Of concurrent requests for the last units, exactly the fitting
// ones succeed. The same key with the same body returns the original reservation, in whatever
// state it is now; with a different body it conflicts.
func (s *Service) Reserve(ctx context.Context, a actor.Actor, req inventory.ReserveRequest) (inventory.Reservation, error) {
	if !domain.ValidRequest(req) {
		return inventory.Reservation{}, inventory.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return inventory.Reservation{}, err
	}
	digest := domain.Digest(req)
	var out inventory.Reservation
	var refused error
	err := s.store.Write(ctx, a.Workspace(), func(tx Tx) error {
		if rec, ok := tx.ByKey(req.IdempotencyKey); ok {
			if rec.Digest == digest {
				out = rec.Reservation
			} else {
				refused = inventory.ErrConflict
			}
			return nil
		}
		if !s.opts.ReservationsEnabled {
			refused = inventory.ErrDisabled
			return nil
		}
		states, floor, err := tx.Groups(req.Group.TypeID)
		if err != nil {
			return err
		}
		if av := find(domain.Compute(states, floor), req.Group); av.Available < req.Quantity {
			refused = &inventory.InsufficientError{Available: av.Available}
			return nil
		}
		rid, err := id.ParseReservation(s.ids.Hex())
		if err != nil {
			return err
		}
		now := s.clock.Now()
		out = inventory.Reservation{ID: rid, Group: req.Group, Quantity: req.Quantity, State: inventory.Active}
		tx.Insert(Record{Reservation: out, Key: req.IdempotencyKey, Digest: digest, OwnerRef: req.OwnerRef, CreatedAt: now, UpdatedAt: now})
		return nil
	})
	switch {
	case errors.Is(err, ErrWorkspaceGone):
		return inventory.Reservation{}, &inventory.InsufficientError{}
	case err != nil:
		return inventory.Reservation{}, settle(err)
	case refused != nil:
		return inventory.Reservation{}, refused
	}
	return out, nil
}

// Release turns an active hold back into stock. Repeating it is safe; a consumed hold is
// ErrWrongState. Another workspace's reservation is ErrNotFound.
func (s *Service) Release(ctx context.Context, a actor.Actor, rid id.Reservation) error {
	return s.finish(ctx, a, rid, inventory.Released)
}

// Consume records that the held goods were used. Repeating it is safe; a released hold is
// ErrWrongState. The units stay deducted until a strictly newer observation.
func (s *Service) Consume(ctx context.Context, a actor.Actor, rid id.Reservation) error {
	return s.finish(ctx, a, rid, inventory.Consumed)
}

func (s *Service) finish(ctx context.Context, a actor.Actor, rid id.Reservation, target inventory.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var refused error
	err := s.store.Write(ctx, a.Workspace(), func(tx Tx) error {
		rec, ok := tx.ByID(rid)
		if !ok {
			refused = inventory.ErrNotFound
			return nil
		}
		changed, err := domain.Finish(rec.Reservation.State, target)
		if err != nil {
			refused = err
			return nil
		}
		if changed {
			tx.SetState(rid, target, s.clock.Now())
		}
		return nil
	})
	switch {
	case errors.Is(err, ErrWorkspaceGone):
		return inventory.ErrNotFound
	case err != nil:
		return settle(err)
	}
	return refused
}
