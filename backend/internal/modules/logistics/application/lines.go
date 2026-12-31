package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// AddLine adds one line. An outbound line names the stock group it draws from; the stock check
// here is a hint, the atomic one is the reservation made by Allocate.
func (s *Service) AddLine(ctx context.Context, a actor.Actor, trip string, version uint64, line NewLine) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	if err := s.requireDispatch(); err != nil {
		return TripView{}, err
	}
	defer s.lockStock(ws)()
	s.flushReleases(ctx, ws)
	if line.Quantity < 1 || line.Quantity > MaxQuantity || (line.ValueLimitHundredths != nil && *line.ValueLimitHundredths < 0) {
		return TripView{}, Invalid("Enter a quantity of at least 1.")
	}
	requirement := "manual"
	if t := trimmed(line.RequirementRef); t != "" {
		if requirement, err = clean(line.RequirementRef); err != nil {
			return TripView{}, err
		}
	}
	switch {
	case line.Leg == domain.Outbound && line.Source != nil && line.Source.TypeID == line.TypeID:
	case line.Leg == domain.Outbound:
		return TripView{}, Invalid("Choose the stock this load comes from, for the same item.")
	case line.Leg == domain.Return && line.Source == nil:
	case line.Leg == domain.Return:
		return TripView{}, Invalid("A shopping line is bought at the destination, not taken from stock.")
	default:
		return TripView{}, Invalid("Choose the outbound or the return leg.")
	}
	unit, known, err := s.d.Volumes.Volume(ctx, line.TypeID)
	if err != nil {
		return TripView{}, s.dependency(err, "volume")
	}
	if !known || unit == 0 {
		return TripView{}, Blocked("The volume of this item is unknown, so it cannot be loaded.")
	}
	var available uint64
	if line.Source != nil {
		av, err := s.d.Stock.Available(ctx, a, *line.Source)
		switch {
		case errors.Is(err, inventory.ErrNotFound), errors.Is(err, inventory.ErrInvalid):
			return TripView{}, ErrNotFound
		case err != nil:
			return TripView{}, s.dependency(err, "availability")
		}
		available = av.Available
	}
	now := s.d.Clock.Now()
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		return s.placeLine(ctx, tx, trip, line, requirement, unit, available, now)
	})
}

// placeLine checks the hold, the capacity and the stock of a line and inserts it. The caller has
// locked the trip and checked its version.
func (s *Service) placeLine(ctx context.Context, tx Tx, trip string, line NewLine, requirement string, unit, available uint64, now clock.Millis) error {
	holds, err := tx.Holds(ctx, trip)
	if err != nil {
		return err
	}
	lines, err := tx.Lines(ctx, trip)
	if err != nil {
		return err
	}
	var hold *HoldRow
	for i := range holds {
		if holds[i].ID == line.HoldID {
			hold = &holds[i]
		}
	}
	if hold == nil {
		return ErrNotFound
	}
	if len(lines) >= MaxLines {
		return Blocked("Too many lines on this trip.")
	}
	if !domain.HoldAccepts(hold.Specialised, hold.Accepted, line.TypeID) {
		return Blocked("That hold does not accept this item.")
	}
	var used uint64
	for _, l := range lines {
		if l.HoldID == hold.ID && l.Leg == line.Leg {
			used = sat(used, satMul(l.Quantity, l.UnitVolumeMicroM3))
		}
	}
	fits, _ := domain.Fit(hold.CapacityMicroM3, used, unit)
	if line.Quantity > fits {
		return &DoesNotFit{Fits: fits}
	}
	if line.Source != nil {
		var planned uint64
		for _, l := range lines {
			if l.Source != nil && *l.Source == *line.Source && l.ReservationID == "" && l.Collected == 0 {
				planned = sat(planned, l.Quantity)
			}
		}
		free := uint64(0)
		if available > planned {
			free = available - planned
		}
		if line.Quantity > free {
			return &Insufficient{Available: free}
		}
	}
	return tx.InsertLine(ctx, NewLineRow{ID: s.newID(), TripID: trip, Leg: line.Leg, HoldID: line.HoldID,
		TypeID: line.TypeID, Quantity: line.Quantity, UnitVolumeMicroM3: unit, Source: line.Source,
		RequirementRef: requirement, ValueLimitHundredths: line.ValueLimitHundredths}, now)
}

// RemoveLine removes a line that was not collected. An allocated line queues a stock release in the
// same transaction, so the release can never be lost to a crash.
func (s *Service) RemoveLine(ctx context.Context, a actor.Actor, trip string, version uint64, line string) (TripView, error) {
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
		row, err := tx.LineIn(ctx, trip, line)
		if err != nil {
			return err
		}
		if row.Collected > 0 {
			return Blocked("Collected goods stay in custody. Mark them delivered, returned or lost.")
		}
		if row.ReservationID != "" {
			if err := tx.QueueRelease(ctx, row.ReservationID); err != nil {
				return err
			}
			if err := tx.InsertEvent(ctx, trip, line, EventReleased, row.TypeID, row.Quantity, row.Quantity, Web, now); err != nil {
				return err
			}
		}
		return tx.DeleteLine(ctx, line)
	})
	if err != nil {
		return TripView{}, err
	}
	s.flushReleases(ctx, ws)
	return view, nil
}

func trimmed(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
