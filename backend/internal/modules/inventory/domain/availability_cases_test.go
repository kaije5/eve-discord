package domain_test

import (
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type groupJSON struct {
	Source     string `json:"source"`
	LocationID string `json:"location_id"`
	TypeID     uint32 `json:"type_id"`
}

func (g groupJSON) key(t testing.TB) inventory.GroupKey {
	src, err := inventory.ParseSource(g.Source)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := strconv.ParseUint(g.LocationID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return inventory.GroupKey{Source: src, LocationID: loc, TypeID: id.Type(g.TypeID)}
}

type availabilityFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Cases      []struct {
		Name   string `json:"name"`
		Floor  uint64 `json:"floor"`
		Groups []struct {
			Group           groupJSON    `json:"group"`
			Eligible        uint64       `json:"eligible"`
			ObservedAt      clock.Millis `json:"observed_at_unix_ms"`
			ActiveReserved  uint64       `json:"active_reserved"`
			ConsumedPending uint64       `json:"consumed_pending"`
		} `json:"groups"`
		Expected []struct {
			Group     groupJSON `json:"group"`
			Eligible  uint64    `json:"eligible"`
			Reserved  uint64    `json:"reserved"`
			Floor     uint64    `json:"floor"`
			Available uint64    `json:"available"`
			Deficit   uint64    `json:"deficit"`
		} `json:"expected"`
	} `json:"cases"`
}

func TestSharedAvailabilityCases(t *testing.T) {
	var f availabilityFile
	cases.Load(t, "cases/inventory-availability/availability.json", &f)
	if len(f.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var states []domain.GroupState
			for _, g := range c.Groups {
				states = append(states, domain.GroupState{Key: g.Group.key(t), Eligible: g.Eligible, ObservedAt: g.ObservedAt, ActiveReserved: g.ActiveReserved, ConsumedPending: g.ConsumedPending})
			}
			rows := domain.Compute(states, c.Floor)
			if len(rows) != len(c.Expected) {
				t.Fatalf("rows %d, expected %d", len(rows), len(c.Expected))
			}
			for _, want := range c.Expected {
				key := want.Group.key(t)
				found := false
				for _, r := range rows {
					if r.Key.Compare(key) != 0 {
						continue
					}
					found = true
					got := r.Availability
					w := inventory.Availability{Eligible: want.Eligible, Reserved: want.Reserved, Floor: want.Floor, Available: want.Available, Deficit: want.Deficit}
					if got != w {
						t.Errorf("%v: got %+v want %+v", want.Group, got, w)
					}
				}
				if !found {
					t.Errorf("no row for %v", want.Group)
				}
			}
		})
	}
}

func TestFinishTransitions(t *testing.T) {
	type c struct {
		cur, target inventory.State
		changed     bool
		err         error
	}
	for _, x := range []c{
		{inventory.Active, inventory.Released, true, nil},
		{inventory.Active, inventory.Consumed, true, nil},
		{inventory.Released, inventory.Released, false, nil},
		{inventory.Consumed, inventory.Consumed, false, nil},
		{inventory.Released, inventory.Consumed, false, inventory.ErrWrongState},
		{inventory.Consumed, inventory.Released, false, inventory.ErrWrongState},
	} {
		changed, err := domain.Finish(x.cur, x.target)
		if changed != x.changed || err != x.err {
			t.Errorf("%v->%v: %v %v", x.cur, x.target, changed, err)
		}
	}
}
