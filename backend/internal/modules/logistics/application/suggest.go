package application

import (
	"context"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// Suggestions lists stock with free units that fits the trip's holds. It is read-only and adds
// nothing: units the trip already plans (lines not yet allocated) are not offered twice, and units
// it reserved are already out of the availability.
func (s *Service) Suggestions(ctx context.Context, a actor.Actor, trip string) ([]Suggestion, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return nil, err
	}
	rec, err := s.d.Store.Trip(ctx, ws, trip)
	if err != nil {
		return nil, err
	}
	if s.d.StockLines == nil {
		return nil, ErrUnavailable
	}
	stock, err := s.d.StockLines.Lines(ctx, a)
	if err != nil {
		return nil, s.dependency(err, "stock")
	}
	var out []Suggestion
	for _, line := range stock {
		if line.Available == 0 {
			continue
		}
		var planned uint64
		for _, l := range rec.Lines {
			if l.Source != nil && *l.Source == line.Group && l.ReservationID == "" && l.Collected == 0 {
				planned = sat(planned, l.Quantity)
			}
		}
		if line.Available <= planned {
			continue
		}
		free := line.Available - planned
		unit, known, err := s.d.Volumes.Volume(ctx, line.Group.TypeID)
		if err != nil {
			return nil, s.dependency(err, "volume")
		}
		var fits *uint64
		if known && unit > 0 {
			var room uint64
			for _, h := range rec.Holds {
				if !domain.HoldAccepts(h.Specialised, h.Accepted, line.Group.TypeID) {
					continue
				}
				var used uint64
				for _, l := range rec.Lines {
					if l.HoldID == h.ID && l.Leg == domain.Outbound {
						used = sat(used, satMul(l.Quantity, l.UnitVolumeMicroM3))
					}
				}
				n, _ := domain.Fit(h.CapacityMicroM3, used, unit)
				room = sat(room, n)
			}
			if room > free {
				room = free
			}
			fits = &room
		}
		out = append(out, Suggestion{Group: line.Group, TypeName: line.TypeName, LocationLabel: line.LocationLabel, Available: free, Fits: fits})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Available != out[j].Available {
			return out[i].Available > out[j].Available
		}
		return out[i].Group.Compare(out[j].Group) < 0
	})
	if len(out) > MaxSuggestions {
		out = out[:MaxSuggestions]
	}
	return out, nil
}

// OpenTrips are the trips of the actor's workspace that /eve-trips shows: not finished, not a
// cancelled trip that holds no goods, and not a draft. At most MaxOpenTripsForDiscord.
func (s *Service) OpenTrips(ctx context.Context, a actor.Actor) ([]TripView, error) {
	list, err := s.List(ctx, a)
	if err != nil {
		return nil, err
	}
	var open []TripView
	for _, sum := range list {
		finished := sum.Phase == domain.Reconciled || (sum.Phase == domain.Cancelled && !sum.CustodyOpen)
		if finished || sum.Phase == domain.Draft {
			continue
		}
		v, err := s.Get(ctx, a, sum.ID)
		if err != nil {
			return nil, err
		}
		open = append(open, v)
		if len(open) == MaxOpenTripsForDiscord {
			break
		}
	}
	return open, nil
}

// Delivered is the return lines whose requirement reference starts with prefix, with what was
// delivered so far: the read-only view planning uses to receive goods once per line. The delivered
// total is cumulative and only ever rises.
func (s *Service) Delivered(ctx context.Context, a actor.Actor, prefix string) ([]DeliveredLine, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return nil, err
	}
	trips, lines, err := s.d.Store.Trips(ctx, ws)
	if err != nil {
		return nil, err
	}
	byTrip := map[string][]LineRow{}
	for _, l := range lines {
		byTrip[l.TripID] = append(byTrip[l.TripID], l)
	}
	var out []DeliveredLine
	for _, t := range trips {
		for _, l := range byTrip[t.ID] {
			if l.Leg == domain.Return && len(l.RequirementRef) >= len(prefix) && l.RequirementRef[:len(prefix)] == prefix {
				out = append(out, DeliveredLine{LineID: l.ID, RequirementRef: l.RequirementRef, TypeID: l.TypeID, Planned: l.Quantity, Delivered: l.Delivered})
			}
		}
	}
	return out, nil
}
