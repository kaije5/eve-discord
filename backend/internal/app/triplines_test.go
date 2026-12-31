package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
)

// The planner's write into logistics, through the kernel port, over the real modules.
func TestThePlannersReturnLineGoesThroughTheKernelPortOnceAndOnlyForItsOwnWorkspace(t *testing.T) {
	w := newPlanWorld(t)
	u := w.signIn(t, pilot(90000271, "Alpha"))
	other := w.signIn(t, pilot(90000272, "Bravo"))
	port := app.NewTripLines(w.r.Logistics())
	ctx := context.Background()
	mine := w.trip(t, u)
	foreign := w.trip(t, other)

	open, err := port.OpenTrips(ctx, w.act(t, u))
	if err != nil || len(open) != 1 || open[0].ID != mine.ID || len(open[0].Holds) != 1 || open[0].DestinationLabel != "Home" {
		t.Fatalf("open trips = %+v, %v", open, err)
	}
	line := trips.NewReturnLine{HoldID: mine.Holds[0].ID, TypeID: planBought, Quantity: 7, RequirementRef: "planning:g:1:1"}
	for i := 0; i < 2; i++ { // the second call is a replay with the version the caller saw
		if err := port.AddReturnLine(ctx, w.act(t, u), mine.ID, open[0].Version, line); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
	got, err := w.r.Logistics().Get(ctx, w.act(t, u), mine.ID)
	if err != nil || len(got.Lines) != 1 || got.Lines[0].Quantity != 7 {
		t.Fatalf("lines = %+v, %v", got.Lines, err)
	}
	// the other workspace's trip is not there for this pilot
	if err := port.AddReturnLine(ctx, w.act(t, u), foreign.ID, foreign.Version, line); !errors.Is(err, trips.ErrNotFound) {
		t.Fatalf("foreign trip: %v", err)
	}
	// a stale first add is a conflict, a cancelled trip a refusal with the module's sentence
	stale := trips.NewReturnLine{HoldID: mine.Holds[0].ID, TypeID: planBought, Quantity: 1, RequirementRef: "planning:g:2:1"}
	if err := port.AddReturnLine(ctx, w.act(t, u), mine.ID, open[0].Version, stale); !errors.Is(err, trips.ErrConflict) {
		t.Fatalf("stale: %v", err)
	}
	if _, err := w.r.Logistics().Cancel(ctx, w.act(t, u), mine.ID, got.Version); err != nil {
		t.Fatal(err)
	}
	var refused trips.Refused
	if err := port.AddReturnLine(ctx, w.act(t, u), mine.ID, got.Version, stale); !errors.As(err, &refused) || refused == "" {
		t.Fatalf("cancelled: %v", err)
	}
	if open, _ := port.OpenTrips(ctx, w.act(t, u)); len(open) != 0 {
		t.Fatalf("a cancelled trip is still open: %+v", open)
	}
}
