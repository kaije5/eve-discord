package pgstore_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

// The planning reference of the design (planning:{goal}:{line}:{revision}).
const ref = "planning:g1:1:1"

func returnLine(v application.TripView, qty uint64, reference string) application.NewReturnLine {
	return application.NewReturnLine{HoldID: v.Holds[0].ID, TypeID: tritanium, Quantity: qty, RequirementRef: reference}
}

func linesWith(v application.TripView, reference string) int {
	n := 0
	for _, l := range v.Lines {
		if l.RequirementRef == reference {
			n++
		}
	}
	return n
}

func TestAddingTheSameReferenceTwiceLeavesOneLine(t *testing.T) {
	r := setup(t)
	v := r.trip()
	first := must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 40, ref)))
	if linesWith(first, ref) != 1 {
		t.Fatalf("lines = %+v", first.Lines)
	}
	// A repeat with the version the caller saw before the first add must not conflict and must add nothing.
	again := must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 40, ref)))
	if linesWith(again, ref) != 1 || len(again.Lines) != 1 {
		t.Fatalf("lines after repeat = %+v", again.Lines)
	}
	if again.Version != first.Version {
		t.Fatalf("a replay bumped the version from %d to %d", first.Version, again.Version)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE trip_id = $1`, v.ID); n != 1 {
		t.Fatalf("rows = %d", n)
	}
}

func TestAnotherReferenceOrTypeIsAnotherLine(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 10, ref)))
	v = must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 10, "planning:g1:1:2")))
	other := returnLine(v, 5, ref)
	other.TypeID = pyerite
	v = must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, other))
	if len(v.Lines) != 3 {
		t.Fatalf("lines = %d", len(v.Lines))
	}
}

func TestAReturnLineNeedsAReference(t *testing.T) {
	r := setup(t)
	v := r.trip()
	for _, bad := range []string{"", "   "} {
		_, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, bad))
		var inv application.Invalid
		if !errors.As(err, &inv) {
			t.Fatalf("reference %q: want Invalid, got %v", bad, err)
		}
	}
}

func TestAReturnLineOnACancelledTripIsRefused(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = must(r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)))
	cancelled := must(r.svc.Cancel(bg, r.a, v.ID, v.Version))
	for _, reference := range []string{ref, "planning:g1:2:1"} { // a replay does not get around it
		_, err := r.svc.AddReturnLine(bg, r.a, v.ID, cancelled.Version, returnLine(v, 1, reference))
		var blocked application.Blocked
		if !errors.As(err, &blocked) {
			t.Fatalf("%s: want Blocked, got %v", reference, err)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE trip_id = $1`, v.ID); n != 1 {
		t.Fatalf("rows = %d", n)
	}
}

func TestOnlyATripNotYetInTransitTakesAReturnLine(t *testing.T) {
	r := setup(t)
	// in transit: everything planned is collected
	v := r.trip()
	v = r.addLine(v, inbound(tritanium, 10, "x:1"))
	v = must(r.svc.Collect(bg, r.a, v.Lines[0].ID, 0, 10, application.Web))
	if v.Phase != "in_transit" {
		t.Fatalf("phase %v", v.Phase)
	}
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("in transit: want Blocked, got %v", err)
	}
	// partly delivered
	v = must(r.svc.Deliver(bg, r.a, v.Lines[0].ID, 0, 4, application.Web))
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("partly delivered: want Blocked, got %v", err)
	}
	// reconciled
	v = must(r.svc.Deliver(bg, r.a, v.Lines[0].ID, 4, 10, application.Web))
	if v.Phase != "reconciled" {
		t.Fatalf("phase %v", v.Phase)
	}
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("reconciled: want Blocked, got %v", err)
	}
	// draft and partly picked up accept
	d := r.trip()
	must(r.svc.AddReturnLine(bg, r.a, d.ID, d.Version, returnLine(d, 1, ref)))
	p := r.trip()
	p = r.addLine(p, inbound(tritanium, 10, "x:1"))
	p = must(r.svc.Collect(bg, r.a, p.Lines[0].ID, 0, 4, application.Web))
	if p.Phase != "partially_picked_up" {
		t.Fatalf("phase %v", p.Phase)
	}
	must(r.svc.AddReturnLine(bg, r.a, p.ID, p.Version, returnLine(p, 1, ref)))
}

func TestAReturnLineKeepsTheHoldAndVolumeRules(t *testing.T) {
	r := setup(t)
	v := r.trip()
	// unknown volume
	bad := returnLine(v, 1, ref)
	bad.TypeID = mystery
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, bad); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("unknown volume: %v", err)
	}
	// does not fit: 100 units fit the 1 m3 hold
	_, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 101, ref))
	var fits *application.DoesNotFit
	if !errors.As(err, &fits) || fits.Fits != 100 {
		t.Fatalf("want DoesNotFit{100}, got %v", err)
	}
	// zero and over-limit quantity
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 0, ref)); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("zero: %v", err)
	}
	// an unknown hold
	ghost := returnLine(v, 1, ref)
	ghost.HoldID = "no-such-hold"
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, ghost); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("unknown hold: %v", err)
	}
	// a stale version on a first add
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version-1, returnLine(v, 1, ref)); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale: %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE trip_id = $1`, v.ID); n != 0 {
		t.Fatalf("a refused add left %d rows", n)
	}
}

func TestAHoldThatRefusesTheItemRefusesTheReturnLine(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "A", DestinationLabel: "B"}))
	v = must(r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "Ore", CapacityMicroM3: 1_000_000, Specialised: true, Accepted: []id.Type{pyerite}}))
	if _, err := r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("want Blocked, got %v", err)
	}
}

func TestConcurrentAddsOfOneReferenceAreDecidedOneAfterTheOther(t *testing.T) {
	r := setup(t)
	v := r.trip()
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = r.svc.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 5, ref))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if rows := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE trip_id = $1 AND requirement_ref = $2`, v.ID, ref); rows != 1 {
		t.Fatalf("rows = %d", rows)
	}
}

func TestAnotherWorkspaceCannotAddAReturnLine(t *testing.T) {
	r := setup(t)
	v := r.trip()
	if _, err := r.svc.AddReturnLine(bg, r.b, v.ID, v.Version, returnLine(v, 1, ref)); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines`); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

func TestPausedDispatchRefusesAReturnLine(t *testing.T) {
	r := setup(t)
	v := r.trip()
	off := r.service(false)
	if _, err := off.AddReturnLine(bg, r.a, v.ID, v.Version, returnLine(v, 1, ref)); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("want ErrPaused, got %v", err)
	}
}

func TestOpenTripsForReturnLinesAreListedPerWorkspaceOnly(t *testing.T) {
	r := setup(t)
	mine := r.trip()
	other := must(r.svc.Create(bg, r.b, application.NewTrip{Name: "Theirs", OriginLabel: "A", DestinationLabel: "Jita 4-4"}))
	other = must(r.svc.AddHold(bg, r.b, other.ID, other.Version, application.HoldSpec{Name: "H", CapacityMicroM3: 1}))
	got := must(r.svc.OpenForReturnLines(bg, r.a))
	if len(got) != 1 || got[0].ID != mine.ID {
		t.Fatalf("workspace A sees %+v", got)
	}
	gotB := must(r.svc.OpenForReturnLines(bg, r.b))
	if len(gotB) != 1 || gotB[0].ID != other.ID || gotB[0].DestinationLabel != "Jita 4-4" {
		t.Fatalf("workspace B sees %+v", gotB)
	}
	if len(gotB[0].Holds) != 1 {
		t.Fatalf("holds = %+v", gotB[0].Holds)
	}
}

func TestOpenTripsLeaveOutTheOnesThatCannotTakeALineAndComeNewestFirst(t *testing.T) {
	r := setup(t)
	old := r.trip()
	r.clk.Advance(time.Minute)
	cancelled := r.trip()
	must(r.svc.Cancel(bg, r.a, cancelled.ID, cancelled.Version))
	r.clk.Advance(time.Minute)
	transit := r.trip()
	transit = r.addLine(transit, inbound(tritanium, 3, "x:1"))
	must(r.svc.Collect(bg, r.a, transit.Lines[0].ID, 0, 3, application.Web))
	r.clk.Advance(time.Minute)
	fresh := r.trip()
	got := must(r.svc.OpenForReturnLines(bg, r.a))
	if len(got) != 2 || got[0].ID != fresh.ID || got[1].ID != old.ID {
		t.Fatalf("got %+v", got)
	}
}
