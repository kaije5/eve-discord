package pgstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

var bg = context.Background()

func TestBothLegsCapacityIsCountedPerLeg(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 500)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 60))
	// 60 of 100 units are used outbound; 50 more do not fit, 40 do.
	_, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, withHold(outbound(tritanium, char, 50), v))
	var fits *application.DoesNotFit
	if !errors.As(err, &fits) || fits.Fits != 40 {
		t.Fatalf("want DoesNotFit{40}, got %v", err)
	}
	// The return leg has its own capacity: the same hold takes a full 100 on the way back.
	v = r.addLine(v, inbound(tritanium, 100, "plan:1"))
	if got := v.Holds[0]; got.UsedOutboundMicroM3 != 600_000 || got.UsedReturnMicroM3 != 1_000_000 {
		t.Fatalf("used outbound %d, return %d", got.UsedOutboundMicroM3, got.UsedReturnMicroM3)
	}
	if v.Phase != domain.Draft {
		t.Fatalf("phase %v", v.Phase)
	}
}

func withHold(l application.NewLine, v application.TripView) application.NewLine {
	l.HoldID = v.Holds[0].ID
	return l
}

func TestAnItemWithoutAVolumeCannotBeLoaded(t *testing.T) {
	r := setup(t)
	v := r.trip()
	_, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, withHold(inbound(mystery, 1, "x"), v))
	var blocked application.Blocked
	if !errors.As(err, &blocked) {
		t.Fatalf("want Blocked, got %v", err)
	}
}

func TestASpecialisedHoldRefusesOtherItems(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "A", DestinationLabel: "B"}))
	v = must(r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "Ore bay", CapacityMicroM3: 1_000_000,
		Specialised: true, Accepted: []id.Type{pyerite}}))
	if !v.Holds[0].Specialised || len(v.Holds[0].Accepted) != 1 {
		t.Fatalf("hold = %+v", v.Holds[0])
	}
	_, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, withHold(inbound(tritanium, 1, "x"), v))
	var blocked application.Blocked
	if !errors.As(err, &blocked) {
		t.Fatalf("want Blocked, got %v", err)
	}
	if _, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, withHold(inbound(pyerite, 1, "x"), v)); err != nil {
		t.Fatal(err)
	}
}

func TestFullJourneyAllocateCollectDeliverReconcile(t *testing.T) {
	r := setup(t)
	g := group(tritanium, char)
	r.inv.set(g, 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 60))
	v = r.addLine(v, inbound(tritanium, 100, "plan:7:out"))

	// An outbound line cannot be collected before it is allocated.
	out, back := v.Lines[0], v.Lines[1]
	if _, err := r.svc.Collect(bg, r.a, out.ID, 0, 60, application.Web); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("collect before allocate: %v", err)
	}

	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	if v.Phase != domain.Allocated || !v.Lines[0].Allocated || r.inv.count(inventory.Active) != 1 {
		t.Fatalf("phase %v, allocated %v, active %d", v.Phase, v.Lines[0].Allocated, r.inv.count(inventory.Active))
	}
	// The same version again is a conflict; the reservation is not made twice.
	if _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version-1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale allocate: %v", err)
	}
	// Allocating again at the current version changes nothing.
	again := must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	if r.inv.count(inventory.Active) != 1 || len(again.History) != 1 {
		t.Fatalf("active %d, history %d", r.inv.count(inventory.Active), len(again.History))
	}
	v = again

	// A pickup takes the whole line at once.
	if _, err := r.svc.Collect(bg, r.a, out.ID, 0, 30, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("partial pickup: %v", err)
	}
	v = must(r.svc.Collect(bg, r.a, out.ID, 0, 60, application.Discord))
	if v.Phase != domain.PartiallyPickedUp || !v.CustodyOpen || r.inv.count(inventory.Consumed) != 1 {
		t.Fatalf("phase %v custody %v consumed %d", v.Phase, v.CustodyOpen, r.inv.count(inventory.Consumed))
	}
	// A repeat of the same confirmation is success and writes nothing.
	same := must(r.svc.Collect(bg, r.a, out.ID, 0, 60, application.Discord))
	if same.Version != v.Version || len(same.History) != len(v.History) {
		t.Fatalf("repeat changed the trip: v%d→v%d, %d→%d events", v.Version, same.Version, len(v.History), len(same.History))
	}
	// A confirmation from a stale view is a conflict: the line is at 0, not at 10.
	if _, err := r.svc.Collect(bg, r.a, back.ID, 10, 50, application.Web); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale collect: %v", err)
	}

	// Return goods: collect at the destination, deliver in two parts.
	v = must(r.svc.Collect(bg, r.a, back.ID, 0, 100, application.Web))
	if v.Phase != domain.InTransit {
		t.Fatalf("phase %v", v.Phase)
	}
	v = must(r.svc.Deliver(bg, r.a, out.ID, 0, 25, application.Web))
	if v.Phase != domain.PartiallyDelivered {
		t.Fatalf("phase %v", v.Phase)
	}
	if _, err := r.svc.Deliver(bg, r.a, out.ID, 25, 90, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("deliver more than collected: %v", err)
	}
	v = must(r.svc.Deliver(bg, r.a, out.ID, 25, 60, application.Web))
	v = must(r.svc.Deliver(bg, r.a, back.ID, 0, 70, application.Web))
	v = must(r.svc.Resolve(bg, r.a, back.ID, 0, 30, false, application.Web))
	if v.Phase != domain.Reconciled || v.CustodyOpen {
		t.Fatalf("phase %v custody %v", v.Phase, v.CustodyOpen)
	}
	// Reconciling again, from the same old numbers, is idempotent: nothing is written twice.
	before := len(v.History)
	v = must(r.svc.Deliver(bg, r.a, back.ID, 0, 70, application.Web))
	if len(v.History) != before {
		t.Fatalf("history grew from %d to %d", before, len(v.History))
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_events WHERE trip_id = $1 AND kind = 'delivered'`, v.ID); n != 3 {
		t.Fatalf("delivered events = %d", n)
	}
}

func TestPlanningSeesCumulativeDeliveredOfReturnLinesByReference(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = r.addLine(v, inbound(tritanium, 80, "plan:7:in:1"))
	v = r.addLine(v, inbound(pyerite, 10, "other:1"))
	line := v.Lines[0]
	must(r.svc.Collect(bg, r.a, line.ID, 0, 80, application.Web))
	must(r.svc.Deliver(bg, r.a, line.ID, 0, 40, application.Web))
	got := must(r.svc.Delivered(bg, r.a, "plan:7:"))
	if len(got) != 1 || got[0].Planned != 80 || got[0].Delivered != 40 || got[0].RequirementRef != "plan:7:in:1" {
		t.Fatalf("delivered = %+v", got)
	}
	if other := must(r.svc.Delivered(bg, r.b, "plan:7:")); len(other) != 0 {
		t.Fatalf("another workspace sees %+v", other)
	}
}

func TestAllocationIsAllOrNothingAndTheShortLineCanBeRetried(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	r.inv.set(group(pyerite, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	v = r.addLine(v, outbound(pyerite, char, 30))
	// Stock disappears between planning and dispatch.
	r.inv.set(group(pyerite, char), 5)
	_, err := r.svc.Allocate(bg, r.a, v.ID, v.Version)
	var short *application.Insufficient
	if !errors.As(err, &short) || short.Available != 5 {
		t.Fatalf("want Insufficient{5}, got %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE reservation_id IS NOT NULL`); n != 0 {
		t.Fatalf("%d lines kept a reservation", n)
	}
	if r.inv.count(inventory.Active) != 0 || r.inv.count(inventory.Released) != 1 {
		t.Fatalf("active %d released %d", r.inv.count(inventory.Active), r.inv.count(inventory.Released))
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_pending_releases`); n != 0 {
		t.Fatalf("%d releases still pending", n)
	}
	// Restocked: the retry takes the next revision of the key, because the first was released.
	r.inv.set(group(pyerite, char), 100)
	got := must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	if got.Phase != domain.Allocated || r.inv.count(inventory.Active) != 2 {
		t.Fatalf("phase %v active %d", got.Phase, r.inv.count(inventory.Active))
	}
	// Only the line whose first hold was given back moved to a fresh key.
	if n := r.count(`SELECT COUNT(*) FROM logistics_lines WHERE revision = 2`); n != 1 {
		t.Fatalf("%d lines moved to a fresh key", n)
	}
}

func TestAFailedReleaseStaysQueuedAndIsRetried(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	rid := must(pendingReservation(r, v))

	down := errors.New("inventory is down")
	r.inv.failRelease = func(_ id.Reservation) error { return down }
	v = must(r.svc.Cancel(bg, r.a, v.ID, v.Version))
	if v.Phase != domain.Cancelled {
		t.Fatalf("phase %v", v.Phase)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_pending_releases`); n != 1 {
		t.Fatalf("pending releases = %d", n)
	}
	if r.inv.state(rid) != inventory.Active {
		t.Fatal("stock was released while inventory was down")
	}
	// Recovery with inventory still down keeps the row and says so.
	if err := r.svc.RecoverPendingReleases(bg); !errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("recover: %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_pending_releases`); n != 1 {
		t.Fatalf("pending releases = %d", n)
	}
	// Inventory is back: the next start releases it and drops the row.
	r.inv.failRelease = nil
	if err := r.svc.RecoverPendingReleases(bg); err != nil {
		t.Fatal(err)
	}
	if r.inv.state(rid) != inventory.Released || r.count(`SELECT COUNT(*) FROM logistics_pending_releases`) != 0 {
		t.Fatalf("state %v, pending %d", r.inv.state(rid), r.count(`SELECT COUNT(*) FROM logistics_pending_releases`))
	}
}

func pendingReservation(r *rig, v application.TripView) (string, error) {
	var rid string
	err := r.conn.QueryRow(bg, `SELECT reservation_id FROM logistics_lines WHERE trip_id = $1`, v.ID).Scan(&rid)
	return rid, err
}

func TestCancelReleasesUncollectedStockAndKeepsCollectedGoodsInCustody(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	r.inv.set(group(pyerite, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	v = r.addLine(v, outbound(pyerite, char, 20))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	v = must(r.svc.Collect(bg, r.a, v.Lines[0].ID, 0, 40, application.Web))

	v = must(r.svc.Cancel(bg, r.a, v.ID, v.Version))
	if v.Phase != domain.Cancelled || !v.CustodyOpen {
		t.Fatalf("phase %v custody %v", v.Phase, v.CustodyOpen)
	}
	if r.inv.count(inventory.Released) != 1 || r.inv.count(inventory.Consumed) != 1 || r.inv.count(inventory.Active) != 0 {
		t.Fatalf("released %d consumed %d active %d", r.inv.count(inventory.Released), r.inv.count(inventory.Consumed), r.inv.count(inventory.Active))
	}
	// A cancelled trip takes no more changes, but the collected goods can still be settled.
	if _, err := r.svc.Edit(bg, r.a, v.ID, v.Version, application.TripEdit{Name: "x", OriginLabel: "a", DestinationLabel: "b"}); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("edit of a cancelled trip: %v", err)
	}
	v = must(r.svc.Deliver(bg, r.a, v.Lines[0].ID, 0, 40, application.Web))
	if v.CustodyOpen {
		t.Fatal("custody still open after delivery")
	}
}

func TestAStaleExitBlocksDispatchAndPickupButNotDelivery(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	one := uint32(1)
	v = must(r.svc.Edit(bg, r.a, v.ID, v.Version, application.TripEdit{Name: "Run", OriginLabel: "Jita", DestinationLabel: "Home",
		Outbound: domain.RouteNote{WormholeCrossings: &one}}))
	v = r.addLine(v, outbound(tritanium, char, 10))
	v = r.addLine(v, inbound(pyerite, 5, "plan:1"))

	if _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("allocate without an exit: %v", err)
	}
	v = must(r.svc.ReportExit(bg, r.a, v.ID, v.Version, application.ExitReport{Label: "J123456", Kind: application.ExitWormhole}))
	if v.Exit == nil || v.Exit.State != domain.Fresh {
		t.Fatalf("exit = %+v", v.Exit)
	}
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))

	r.clk.Advance(3 * time.Hour)
	got := must(r.svc.Get(bg, r.a, v.ID))
	if got.Exit.State != domain.Stale {
		t.Fatalf("exit state %v", got.Exit.State)
	}
	if _, err := r.svc.Collect(bg, r.a, v.Lines[0].ID, 0, 10, application.Web); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("pickup with a stale exit: %v", err)
	}
	if r.inv.count(inventory.Consumed) != 0 {
		t.Fatal("stock was consumed although the pickup was refused")
	}
	// Goods on the return leg are already in hand; a stale exit does not stop their delivery.
	must(r.svc.Collect(bg, r.a, v.Lines[1].ID, 0, 5, application.Web))
	must(r.svc.Deliver(bg, r.a, v.Lines[1].ID, 0, 5, application.Web))
}

func TestPausedDispatchRefusesNewWork(t *testing.T) {
	r := setup(t)
	paused := r.service(false)
	if _, err := paused.Create(bg, r.a, application.NewTrip{Name: "x", OriginLabel: "a", DestinationLabel: "b"}); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("create: %v", err)
	}
	v := r.trip()
	if _, err := paused.Allocate(bg, r.a, v.ID, v.Version); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("allocate: %v", err)
	}
	// Reading stays possible.
	if got := must(paused.Get(bg, r.a, v.ID)); got.DispatchEnabled {
		t.Fatal("view claims dispatch is enabled")
	}
}

func TestAnotherWorkspaceCannotSeeOrChangeATrip(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = r.addLine(v, inbound(tritanium, 5, "plan:1"))
	if _, err := r.svc.Get(bg, r.b, v.ID); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, err := r.svc.Collect(bg, r.b, v.Lines[0].ID, 0, 5, application.Web); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("collect: %v", err)
	}
	if _, err := r.svc.Cancel(bg, r.b, v.ID, v.Version); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("cancel: %v", err)
	}
	if list := must(r.svc.List(bg, r.b)); len(list) != 0 {
		t.Fatalf("list = %+v", list)
	}
}

func TestVersionConflictsAndLimits(t *testing.T) {
	r := setup(t)
	v := r.trip()
	if _, err := r.svc.AddHold(bg, r.a, v.ID, v.Version-1, application.HoldSpec{Name: "x", CapacityMicroM3: 1}); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale hold: %v", err)
	}
	for i := 1; i < application.MaxHolds; i++ {
		v = must(r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "h", CapacityMicroM3: 1}))
	}
	if _, err := r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "h", CapacityMicroM3: 1}); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("21st hold: %v", err)
	}
}

func TestTheOpenTripLimitHoldsUnderConcurrentCreates(t *testing.T) {
	r := setup(t)
	for i := 0; i < application.MaxTrips-1; i++ {
		must(r.svc.Create(bg, r.a, application.NewTrip{Name: "t", OriginLabel: "a", DestinationLabel: "b"}))
	}
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() {
			_, err := r.svc.Create(bg, r.a, application.NewTrip{Name: "t", OriginLabel: "a", DestinationLabel: "b"})
			errs <- err
		}()
	}
	made := 0
	for i := 0; i < 6; i++ {
		if err := <-errs; err == nil {
			made++
		} else if !errors.As(err, new(application.Blocked)) {
			t.Fatal(err)
		}
	}
	if made != 1 || r.count(`SELECT COUNT(*) FROM logistics_trips WHERE workspace_id = $1`, wsA) != application.MaxTrips {
		t.Fatalf("created %d, total %d", made, r.count(`SELECT COUNT(*) FROM logistics_trips WHERE workspace_id = $1`, wsA))
	}
}

func TestAllocatingOneTripTwiceAtOnceReservesEachLineOnce(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version); done <- err }()
	}
	ok := 0
	for i := 0; i < 2; i++ {
		if err := <-done; err == nil {
			ok++
		} else if !errors.Is(err, application.ErrConflict) {
			t.Fatal(err)
		}
	}
	if ok != 1 || r.inv.count(inventory.Active) != 1 {
		t.Fatalf("succeeded %d, active holds %d", ok, r.inv.count(inventory.Active))
	}
}

func TestTheLastUnitsGoToOneOfTwoTrips(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 50)
	first, second := r.trip(), r.trip()
	first = r.addLine(first, outbound(tritanium, char, 50))
	second = r.addLine(second, outbound(tritanium, char, 50))
	// Planning hints are advisory: both lines were accepted, only one allocation can win.
	done := make(chan error, 2)
	for _, v := range []application.TripView{first, second} {
		go func() { _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version); done <- err }()
	}
	won := 0
	for i := 0; i < 2; i++ {
		if err := <-done; err == nil {
			won++
		} else if !errors.As(err, new(*application.Insufficient)) {
			t.Fatal(err)
		}
	}
	if won != 1 || r.inv.count(inventory.Active) != 1 {
		t.Fatalf("won %d, active %d", won, r.inv.count(inventory.Active))
	}
}

func TestTwoPickupsOfOneLineRecordOneEventAndConsumeOnce(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	done := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { _, err := r.svc.Collect(bg, r.a, v.Lines[0].ID, 0, 40, application.Discord); done <- err }()
	}
	for i := 0; i < 4; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_events WHERE kind = 'collected'`); n != 1 {
		t.Fatalf("collected events = %d", n)
	}
	if r.inv.consumes != 1 {
		t.Fatalf("consumed %d times", r.inv.consumes)
	}
}

func TestRemovingAnAllocatedLineQueuesAndFlushesItsRelease(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 40))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	v = must(r.svc.RemoveLine(bg, r.a, v.ID, v.Version, v.Lines[0].ID))
	if len(v.Lines) != 0 || r.inv.count(inventory.Released) != 1 || r.count(`SELECT COUNT(*) FROM logistics_pending_releases`) != 0 {
		t.Fatalf("lines %d released %d", len(v.Lines), r.inv.count(inventory.Released))
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_events WHERE kind = 'released'`); n != 1 {
		t.Fatalf("released events = %d", n)
	}
}

func TestSuggestionsListFreeStockThatFitsTheHold(t *testing.T) {
	r := setup(t)
	g := group(tritanium, char)
	r.inv.set(g, 500)
	svc := r.serviceWithLines([]application.StockLine{{Group: g, Available: 500}})
	v := r.trip()
	got := must(svc.Suggestions(bg, r.a, v.ID))
	if len(got) != 1 || got[0].Available != 500 || got[0].Fits == nil || *got[0].Fits != 100 {
		t.Fatalf("suggestions = %+v", got)
	}
}
