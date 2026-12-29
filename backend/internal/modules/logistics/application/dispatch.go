package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// dependency turns a failure of a consumed module into what callers see: a cancelled caller stays
// cancelled, everything else is "unavailable" and the cause goes to the log only.
func (s *Service) dependency(err error, what string) error {
	if fault.IsCancellation(err) {
		return err
	}
	warn("logistics: a dependency failed: " + what)
	return Unavailable(err)
}

// reservationFailure maps a refused reservation to the answer the pilot sees.
func (s *Service) reservationFailure(err error) error {
	var ins *inventory.InsufficientError
	switch {
	case errors.As(err, &ins):
		return &Insufficient{Available: ins.Available}
	case errors.Is(err, inventory.ErrDisabled):
		return Blocked("New reservations are switched off.")
	case errors.Is(err, inventory.ErrInvalid):
		return Invalid("This load cannot be reserved.")
	}
	return s.dependency(err, "reservation")
}

// requireFreshExit: a wormhole route needs an exit reported within the limit; a gate route does not.
func (s *Service) requireFreshExit(t TripRow) error {
	if !domain.NeedsFreshExit(t.Outbound, t.Inbound) {
		return nil
	}
	if t.Exit == nil {
		return Blocked("Report the exit before dispatch: this route crosses a wormhole.")
	}
	if domain.ExitStateAt(t.Exit.At, s.d.Clock.Now(), s.d.Settings.ExitStaleAfter) == domain.Stale {
		return Blocked("The exit report is stale. Confirm the exit again before dispatch.")
	}
	return nil
}

// Allocate reserves the stock of every outbound line that has no reservation, all or nothing: if one
// line cannot be reserved the others made in this call are given back and nothing is saved.
//
// The reservation and the row it belongs to live in different modules and cannot share a
// transaction. Each line's reservation has a persisted idempotency key
// (logistics:{trip}:{line}:{revision}), so after a crash between the two the next call finds the
// same reservation and saves it. If the key's reservation was released, the revision moves on.
// A failure retires the keys it made and queues their release in the database before it returns,
// so a release that fails stays retryable (recoverPending) instead of leaving stock reserved.
func (s *Service) Allocate(ctx context.Context, a actor.Actor, trip string, version uint64) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	if err := s.requireDispatch(); err != nil {
		return TripView{}, err
	}
	defer s.lockStock(ws)()
	rec, err := s.d.Store.Trip(ctx, ws, trip)
	if err != nil {
		return TripView{}, err
	}
	row, lines := rec.Trip, rec.Lines
	if row.Version != version {
		return TripView{}, ErrConflict
	}
	if row.CancelledAt != nil {
		return TripView{}, Blocked("This trip is cancelled.")
	}
	if len(lines) == 0 {
		return TripView{}, Invalid("Add at least one line first.")
	}
	if err := s.requireFreshExit(row); err != nil {
		return TripView{}, err
	}
	s.flushReleases(ctx, ws)

	var want []Line
	byLine := map[string]LineRow{}
	for _, l := range lines {
		if l.Source != nil && l.ReservationID == "" && l.Collected == 0 {
			want = append(want, Line{ID: l.ID, Revision: l.Revision, Source: *l.Source, Quantity: l.Quantity})
			byLine[l.ID] = l
		}
	}
	made, err := s.alloc.Reserve(ctx, a, trip, want)
	if err != nil {
		if gbErr := s.giveBack(ctx, ws, made); gbErr != nil {
			return TripView{}, gbErr
		}
		return TripView{}, s.reservationFailure(err)
	}
	now := s.d.Clock.Now()
	view, err := s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		for _, h := range made {
			ok, err := tx.SetReservation(ctx, h.Line.ID, h.Reservation.String(), h.Revision, now)
			if err != nil {
				return err
			}
			if !ok {
				return ErrConflict
			}
			l := byLine[h.Line.ID]
			if err := tx.InsertEvent(ctx, trip, l.ID, EventAllocated, l.TypeID, l.Quantity, l.Quantity, Web, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if gbErr := s.giveBack(ctx, ws, made); gbErr != nil {
			return TripView{}, gbErr
		}
		return TripView{}, err
	}
	return view, nil
}

// giveBack retires the keys of holds that were not saved and durably queues their release before
// the original error is returned.
func (s *Service) giveBack(ctx context.Context, ws id.Workspace, made []Held) error {
	if len(made) == 0 {
		return nil
	}
	// The caller may have been cancelled; the give-back must still happen.
	fresh := context.WithoutCancel(ctx)
	err := s.d.Store.Update(fresh, ws, func(ctx context.Context, tx Tx) error {
		for _, h := range made {
			saved, err := tx.ReservationSaved(ctx, h.Line.ID, h.Reservation.String())
			if err != nil {
				return err
			}
			if saved {
				continue
			}
			if err := tx.AdvanceRevision(ctx, h.Line.ID, h.Revision+1); err != nil {
				return err
			}
			if err := tx.QueueRelease(ctx, h.Reservation.String()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.flushReleases(fresh, ws)
	return nil
}

// Cancel cancels a trip. Reservations of lines not yet collected are released. Collected goods are
// never released: they stay in the pilot's custody until marked delivered, returned or lost.
func (s *Service) Cancel(ctx context.Context, a actor.Actor, trip string, version uint64) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	defer s.lockStock(ws)()
	now := s.d.Clock.Now()
	view, err := s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		lines, err := tx.Lines(ctx, trip)
		if err != nil {
			return err
		}
		if domain.PhaseOf(false, states(lines)) == domain.Reconciled {
			return Blocked("This trip is complete; there is nothing to cancel.")
		}
		for _, l := range lines {
			if l.Collected != 0 || l.ReservationID == "" {
				continue
			}
			if err := tx.QueueRelease(ctx, l.ReservationID); err != nil {
				return err
			}
			if err := tx.ClearReservation(ctx, l.ID); err != nil {
				return err
			}
			if err := tx.InsertEvent(ctx, trip, l.ID, EventReleased, l.TypeID, l.Quantity, l.Quantity, Web, now); err != nil {
				return err
			}
		}
		return tx.MarkCancelled(ctx, trip, now)
	})
	if err != nil {
		return TripView{}, err
	}
	s.flushReleases(ctx, ws)
	return view, nil
}

// RecoverPendingReleases retries releases that survived a restart. Run it at start.
func (s *Service) RecoverPendingReleases(ctx context.Context) error {
	workspaces, err := s.d.Store.PendingWorkspaces(ctx)
	if err != nil {
		return err
	}
	var failed bool
	for _, ws := range workspaces {
		unlock := s.lockStock(ws)
		if err := s.finishReleases(ctx, ws); err != nil {
			failed = true
		}
		unlock()
	}
	if failed {
		return ErrUnavailable
	}
	return nil
}

// flushReleases tries the pending releases of a workspace. A failure is only logged: the rows stay
// and the next call, or the next start, tries again.
func (s *Service) flushReleases(ctx context.Context, ws id.Workspace) {
	if err := s.finishReleases(ctx, ws); err != nil {
		warn("logistics stock release is pending; will retry")
	}
}

func (s *Service) finishReleases(ctx context.Context, ws id.Workspace) error {
	pending, err := s.d.Store.Pending(ctx, ws)
	if err != nil {
		return err
	}
	var failed bool
	act := s.d.ActorFor(ws)
	for _, raw := range pending {
		rid, err := id.ParseReservation(raw)
		if err != nil {
			// A malformed id can never be released; it must not hold the others back.
			warn("logistics: a pending release names no valid reservation")
			failed = true
			continue
		}
		switch err := s.d.Stock.Release(ctx, act, rid); {
		case err == nil, errors.Is(err, inventory.ErrNotFound):
		case errors.Is(err, inventory.ErrWrongState):
			// Inventory already consumed the stock; a release can never undo that.
			warn("logistics release found already consumed stock")
		default:
			failed = true
			continue
		}
		if err := s.d.Store.DonePending(ctx, ws, raw); err != nil {
			return err
		}
	}
	if failed {
		return ErrUnavailable
	}
	return nil
}
