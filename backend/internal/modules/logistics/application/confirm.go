package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

const allAtOnce = "An outbound line is collected all at once. Remove it and add the part you took."

// confirm moves one total of a line from what the caller saw to what the caller wants. A line
// already at the target answers success and changes nothing; a line at neither is a conflict. The
// custody event is unique per line, kind and resulting total, so even a retry that raced past the
// check cannot write the same step twice.
func (s *Service) confirm(ctx context.Context, a actor.Actor, line string, c Counter, expected, target uint64, ch Channel) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	defer s.lockStock(ws)()
	pre, err := s.d.Store.Line(ctx, ws, line)
	if err != nil {
		return TripView{}, err
	}
	tripID := pre.TripID
	consumed := false
	// An outbound pickup consumes the line's reservation, outside the transaction (inventory is
	// another module). If a cancellation commits in between, the pickup is still recorded, because
	// the stock is already consumed; consuming twice is safe, so a retry after a failure repeats it.
	if c == Collected && pre.Source != nil && c.Of(pre) == expected && target != c.Of(pre) {
		if expected != 0 || target != pre.Quantity {
			return TripView{}, Invalid(allAtOnce)
		}
		if pre.ReservationID == "" {
			return TripView{}, Blocked("Allocate the trip first.")
		}
		trip, err := s.d.Store.TripHeader(ctx, ws, tripID)
		if err != nil {
			return TripView{}, err
		}
		if trip.CancelledAt != nil {
			return TripView{}, Blocked("This trip is cancelled.")
		}
		if err := s.requireFreshExit(trip); err != nil {
			return TripView{}, err
		}
		rid, err := id.ParseReservation(pre.ReservationID)
		if err != nil {
			return TripView{}, Unavailable(err)
		}
		switch err := s.d.Stock.Consume(ctx, a, rid); {
		case err == nil:
		case errors.Is(err, inventory.ErrWrongState), errors.Is(err, inventory.ErrNotFound):
			return TripView{}, Blocked("The stock held for this line was released. Allocate the trip again.")
		default:
			return TripView{}, s.dependency(err, "consume")
		}
		consumed = true
	}

	now := s.d.Clock.Now()
	return s.write(ctx, ws, tripID, func(ctx context.Context, tx Tx) error {
		trip, err := tx.LockTrip(ctx, tripID)
		if err != nil {
			return err
		}
		l, err := tx.LineOf(ctx, line)
		if err != nil {
			return err
		}
		current := c.Of(l)
		if current == target {
			return nil
		}
		if expected != current || target < current {
			return ErrConflict
		}
		switch c {
		case Collected:
			if trip.CancelledAt != nil && !consumed {
				return Blocked("This trip is cancelled.")
			}
			if target > l.Quantity {
				return Invalid("That is more than the line holds.")
			}
			if l.Source != nil {
				if expected != 0 || target != l.Quantity {
					return Invalid(allAtOnce)
				}
				if l.ReservationID == "" && !consumed {
					return Blocked("Allocate the trip first.")
				}
			}
		default:
			others := l.Delivered + l.Returned + l.Lost - current
			if target+others > l.Collected {
				return Invalid("You can only handle goods you have collected.")
			}
		}
		ok, err := tx.SetCounter(ctx, line, c, expected, target, now)
		if err != nil {
			return err
		}
		if !ok {
			return ErrConflict
		}
		if err := tx.InsertEvent(ctx, tripID, line, c.Event(), l.TypeID, target-current, target, ch, now); err != nil {
			return err
		}
		return tx.Touch(ctx, tripID, now)
	})
}

// Collect is "collected is now target; I saw expected". Idempotent.
func (s *Service) Collect(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch Channel) (TripView, error) {
	return s.confirm(ctx, a, line, Collected, expected, target, ch)
}

// Deliver is "delivered is now target; I saw expected". Idempotent.
func (s *Service) Deliver(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch Channel) (TripView, error) {
	return s.confirm(ctx, a, line, Delivered, expected, target, ch)
}

// Resolve is "returned (or lost) is now target; I saw expected". Idempotent. Returning goods to
// stock records that the pilot has them again; nothing is created in stock.
func (s *Service) Resolve(ctx context.Context, a actor.Actor, line string, expected, target uint64, lost bool, ch Channel) (TripView, error) {
	c := Returned
	if lost {
		c = Lost
	}
	return s.confirm(ctx, a, line, c, expected, target, ch)
}
