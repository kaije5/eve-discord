package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

// Compile-time proof that the logistics adapter fits the kernel port a planner writes through.
var _ trips.ReturnLines = tripLines{}

// tripLines gives a planner the one write it may make into logistics, in the shape of the kernel
// port, so the planner never imports logistics (ADR 0046).
type tripLines struct{ svc *logapp.Service }

// NewTripLines is the kernel port over the wired trip service.
func NewTripLines(svc *logapp.Service) trips.ReturnLines { return tripLines{svc} }

func (t tripLines) OpenTrips(ctx context.Context, a actor.Actor) ([]trips.OpenTrip, error) {
	views, err := t.svc.OpenForReturnLines(ctx, a)
	if err != nil {
		return nil, tripError(err)
	}
	out := make([]trips.OpenTrip, 0, len(views))
	for _, v := range views {
		trip := trips.OpenTrip{ID: v.ID, Name: v.Name, Version: v.Version, OriginLabel: v.OriginLabel,
			DestinationLabel: v.DestinationLabel, UpdatedAt: v.UpdatedAt}
		for _, h := range v.Holds {
			trip.Holds = append(trip.Holds, trips.Hold{ID: h.ID, Name: h.Name, CapacityMicroM3: h.CapacityMicroM3,
				Specialised: h.Specialised, Accepted: h.Accepted})
		}
		out = append(out, trip)
	}
	return out, nil
}

func (t tripLines) AddReturnLine(ctx context.Context, a actor.Actor, trip string, version uint64, l trips.NewReturnLine) error {
	_, err := t.svc.AddReturnLine(ctx, a, trip, version, logapp.NewReturnLine{HoldID: l.HoldID, TypeID: l.TypeID,
		Quantity: l.Quantity, RequirementRef: l.RequirementRef, ValueLimitHundredths: l.ValueLimitHundredths})
	return tripError(err)
}

// tripError maps logistics failures to the kernel's. The text of a refusal is logistics' own fixed
// sentence; nothing else is passed on.
func tripError(err error) error {
	var (
		blocked logapp.Blocked
		invalid logapp.Invalid
		fit     *logapp.DoesNotFit
	)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, logapp.ErrNotFound):
		return trips.ErrNotFound
	case errors.Is(err, logapp.ErrConflict):
		return trips.ErrConflict
	case errors.Is(err, logapp.ErrPaused):
		return trips.ErrPaused
	case errors.As(err, &blocked):
		return trips.Refused(blocked)
	case errors.As(err, &invalid):
		return trips.Refused(invalid)
	case errors.As(err, &fit):
		return trips.Refused(fmt.Sprintf("Only %d of that item fit in this hold.", fit.Fits))
	case errors.Is(err, logapp.ErrUnavailable):
		return trips.ErrUnavailable
	}
	return err
}
