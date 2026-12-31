package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// NewReturnLine is a return line another module asks for. The reference is required: it is the
// key that makes the call idempotent and the key the receipt is attributed by.
type NewReturnLine struct {
	HoldID               string
	TypeID               id.Type
	Quantity             uint64
	RequirementRef       string
	ValueLimitHundredths *int64
}

// takesReturnLines is true for the phases that still take a return line: the trip has not left yet.
func takesReturnLines(p domain.Phase) bool {
	return p == domain.Draft || p == domain.Allocated || p == domain.PartiallyPickedUp
}

// AddReturnLine adds a return line once per (trip, reference, type). A repeat returns the trip as it
// is, adds nothing and does not check the version, so a caller that retries after a lost answer
// cannot add a second line or fail on the version its own first call advanced. A first add
// checks the version and the same hold, volume and capacity rules as AddLine. A cancelled trip, or
// one that is in transit or later, is refused even for a repeat.
func (s *Service) AddReturnLine(ctx context.Context, a actor.Actor, trip string, version uint64, line NewReturnLine) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	if err := s.requireDispatch(); err != nil {
		return TripView{}, err
	}
	requirement, err := clean(line.RequirementRef)
	if err != nil {
		return TripView{}, Invalid("A return line needs the reference of the plan it belongs to.")
	}
	if line.Quantity < 1 || line.Quantity > MaxQuantity || (line.ValueLimitHundredths != nil && *line.ValueLimitHundredths < 0) {
		return TripView{}, Invalid("Enter a quantity of at least 1.")
	}
	defer s.lockStock(ws)()
	unit, known, err := s.d.Volumes.Volume(ctx, line.TypeID)
	if err != nil {
		return TripView{}, s.dependency(err, "volume")
	}
	if !known || unit == 0 {
		return TripView{}, Blocked("The volume of this item is unknown, so it cannot be loaded.")
	}
	now := s.d.Clock.Now()
	full := NewLine{Leg: domain.Return, HoldID: line.HoldID, TypeID: line.TypeID, Quantity: line.Quantity,
		RequirementRef: requirement, ValueLimitHundredths: line.ValueLimitHundredths}
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		row, err := tx.LockTrip(ctx, trip)
		if err != nil {
			return err
		}
		if row.CancelledAt != nil {
			return Blocked("This trip is cancelled.")
		}
		lines, err := tx.Lines(ctx, trip)
		if err != nil {
			return err
		}
		if !takesReturnLines(domain.PhaseOf(false, states(lines))) {
			return Blocked("This trip is already under way. Choose a trip that has not left yet.")
		}
		for _, l := range lines {
			if l.Leg == domain.Return && l.RequirementRef == requirement && l.TypeID == line.TypeID {
				return nil
			}
		}
		if row.Version != version {
			return ErrConflict
		}
		if err := tx.Touch(ctx, trip, now); err != nil {
			return err
		}
		return s.placeLine(ctx, tx, trip, full, requirement, unit, 0, now)
	})
}

// OpenForReturnLines lists the trips that take a return line, newest change first: not cancelled and
// not yet in transit, so a draft, an allocated trip or one partly picked up. Only the actor's
// workspace is read. Each comes with its holds, so the caller can choose one.
func (s *Service) OpenForReturnLines(ctx context.Context, a actor.Actor) ([]TripView, error) {
	list, err := s.List(ctx, a)
	if err != nil {
		return nil, err
	}
	var out []TripView
	for _, sum := range list {
		if !takesReturnLines(sum.Phase) {
			continue
		}
		v, err := s.Get(ctx, a, sum.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
