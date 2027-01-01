package pgstore_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

func one(n uint32) *uint32 { return &n }

// twoLines is a draft trip with an outbound line of 50 Tritanium and a return line of 100, stock 100.
func twoLines(r *rig) application.TripView {
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 50))
	return r.addLine(v, inbound(tritanium, 100, "plan:1"))
}

func TestAddingToAnAllocatedTripUsesTheRemainingStock(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	// Only 80 are on hand: 50 are reserved, 20 more are planned, so 10 are left to plan.
	r.inv.set(group(tritanium, char), 80)
	v = r.addLine(v, outbound(tritanium, char, 20))
	var ins *application.Insufficient
	l := outbound(tritanium, char, 15)
	l.HoldID = v.Holds[0].ID
	if _, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, l); !errors.As(err, &ins) || ins.Available != 10 {
		t.Fatalf("err = %v, want 10 available", err)
	}
}

func TestAGateOnlyRouteIgnoresTheAgeOfTheExitReport(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	v = must(r.svc.Edit(bg, r.a, v.ID, v.Version, application.TripEdit{Name: "Run", OriginLabel: "Jita", DestinationLabel: "Home",
		Outbound: domain.RouteNote{GateJumps: one(5), WormholeCrossings: one(0)}, Inbound: domain.RouteNote{GateJumps: one(5), WormholeCrossings: one(0)}}))
	v = must(r.svc.ReportExit(bg, r.a, v.ID, v.Version, application.ExitReport{Label: "Gate", Kind: application.ExitGate}))
	r.clk.Advance(48 * time.Hour)
	if got := must(r.svc.Allocate(bg, r.a, v.ID, v.Version)); got.Phase != domain.Allocated {
		t.Fatalf("phase %v", got.Phase)
	}
}

func TestAnotherWorkspaceAndAStaleVersionCannotAllocate(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	if _, err := r.svc.Allocate(bg, r.b, v.ID, v.Version); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("other workspace: %v", err)
	}
	if _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version-1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	if r.inv.count(inventory.Active) != 0 {
		t.Fatal("a refused allocation reserved stock")
	}
}

// A reservation a crashed process made under the line's key, before the row could save it, is
// adopted by the next allocation instead of being doubled.
func TestAReservationMadeBeforeACrashIsAdoptedNotDoubled(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	line := v.Lines[0]
	var revision uint64
	if err := r.conn.QueryRow(bg, `SELECT revision FROM logistics_lines WHERE line_id = $1`, line.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := r.inv.Reserve(bg, r.a, inventory.ReserveRequest{IdempotencyKey: application.Key(v.ID, line.ID, revision),
		OwnerRef: fmt.Sprintf("trip:%s:line:%s", v.ID, line.ID), Group: *line.Source, Quantity: line.Quantity}); err != nil {
		t.Fatal(err)
	}
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	if !v.Lines[0].Allocated || r.inv.count(inventory.Active) != 1 {
		t.Fatalf("allocated %v, %d active reservations", v.Lines[0].Allocated, r.inv.count(inventory.Active))
	}
}

func TestATripWithNothingOnItCannotBeAllocated(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Empty", OriginLabel: "a", DestinationLabel: "b"}))
	if _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("err = %v", err)
	}
}

func TestPausedDispatchAndSwitchedOffReservationsRefuseAllocation(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	r.inv.failReserve = func(inventory.ReserveRequest) error { return inventory.ErrDisabled }
	var blocked application.Blocked
	if _, err := r.svc.Allocate(bg, r.a, v.ID, v.Version); !errors.As(err, &blocked) || !contains(string(blocked), "switched off") {
		t.Fatalf("err = %v", err)
	}
	if r.inv.count(inventory.Active) != 0 {
		t.Fatal("a refused reservation left stock held")
	}
	if _, err := r.service(false).Allocate(bg, r.a, v.ID, v.Version); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("paused: %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// Lines.

func TestAForeignHoldOrAStaleVersionIsRefusedAndAPauseRefusesNewLines(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	mine := r.trip()
	theirs := must(r.svc.Create(bg, r.b, application.NewTrip{Name: "x", OriginLabel: "a", DestinationLabel: "b"}))
	l := outbound(tritanium, char, 1)
	l.HoldID = mine.Holds[0].ID
	if _, err := r.svc.AddLine(bg, r.b, theirs.ID, theirs.Version, l); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("a hold of another workspace: %v", err)
	}
	if _, err := r.svc.AddLine(bg, r.a, mine.ID, mine.Version-1, l); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	if _, err := r.service(false).AddLine(bg, r.a, mine.ID, mine.Version, l); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("paused: %v", err)
	}
}

func TestAKnownVolumeInAGeneralHoldIsLoadedAndCounted(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.addLine(r.trip(), outbound(tritanium, char, 60))
	l := v.Lines[0]
	if len(v.Lines) != 1 || l.LoadedVolumeMicroM3 != 600_000 || l.TypeName == nil || *l.TypeName != "Tritanium" || l.Allocated {
		t.Fatalf("line %+v", l)
	}
	if v.Holds[0].UsedOutboundMicroM3 != 600_000 || v.Holds[0].UsedReturnMicroM3 != 0 || v.Phase != domain.Draft {
		t.Fatalf("hold %+v phase %v", v.Holds[0], v.Phase)
	}
}

func TestAnOutboundLineNeedsStockAndAReturnLineMustNotNameOne(t *testing.T) {
	r := setup(t)
	v := r.trip()
	add := func(l application.NewLine) error {
		l.HoldID = v.Holds[0].ID
		_, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, l)
		return err
	}
	noSource := outbound(tritanium, char, 5)
	noSource.Source = nil
	wrongType := outbound(tritanium, char, 5)
	wrongGroup := group(pyerite, char)
	wrongType.Source = &wrongGroup
	returnWithSource := inbound(tritanium, 5, "manual")
	g := group(tritanium, char)
	returnWithSource.Source = &g
	for name, l := range map[string]application.NewLine{"no source": noSource, "source of another type": wrongType, "a return line with a source": returnWithSource} {
		if err := add(l); !errors.As(err, new(application.Invalid)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r.inv.set(group(tritanium, char), 40)
	var ins *application.Insufficient
	if err := add(outbound(tritanium, char, 41)); !errors.As(err, &ins) || ins.Available != 40 {
		t.Fatalf("err = %v", err)
	}
}

func TestRemovingALineFreesItsCapacityAndAHoldInUseCannotBeRemoved(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.addLine(r.trip(), outbound(tritanium, char, 100))
	if _, err := r.svc.RemoveHold(bg, r.a, v.ID, v.Version, v.Holds[0].ID); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("a hold in use: %v", err)
	}
	v = must(r.svc.RemoveLine(bg, r.a, v.ID, v.Version, v.Lines[0].ID))
	if len(v.Lines) != 0 || v.Holds[0].UsedOutboundMicroM3 != 0 {
		t.Fatalf("lines %d used %d", len(v.Lines), v.Holds[0].UsedOutboundMicroM3)
	}
}

func TestTheShoppingListKeepsWhoAskedForEachRow(t *testing.T) {
	r := setup(t)
	limit := int64(15_000_000)
	v := r.trip()
	for _, row := range []struct {
		ref string
		qty uint64
	}{{"build A", 20}, {"build B", 30}} {
		l := inbound(tritanium, row.qty, row.ref)
		l.ValueLimitHundredths = &limit
		v = r.addLine(v, l)
	}
	if len(v.Lines) != 2 || v.Lines[0].RequirementRef != "build A" || v.Lines[0].Quantity != 20 || v.Lines[1].RequirementRef != "build B" || v.Lines[1].Quantity != 30 {
		t.Fatalf("lines %+v", v.Lines)
	}
	for _, l := range v.Lines {
		if l.ValueLimitHundredths == nil || *l.ValueLimitHundredths != limit {
			t.Fatalf("value limit lost: %+v", l)
		}
	}
}

func TestTwoLinesOfOneTripCannotPlanTheSameUnitsTwice(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 70)
	v := r.addLine(r.trip(), outbound(tritanium, char, 50))
	l := outbound(tritanium, char, 30)
	l.HoldID = v.Holds[0].ID
	var ins *application.Insufficient
	if _, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, l); !errors.As(err, &ins) || ins.Available != 20 {
		t.Fatalf("err = %v", err)
	}
}

// The trip itself.

func TestAnEditOnAStaleVersionIsAConflictAndChangesNothing(t *testing.T) {
	r := setup(t)
	v := r.trip()
	edit := func(name string) application.TripEdit {
		return application.TripEdit{Name: name, OriginLabel: "Home", DestinationLabel: "Jita", Outbound: domain.RouteNote{GateJumps: one(9), WormholeCrossings: one(0)}}
	}
	edited := must(r.svc.Edit(bg, r.a, v.ID, v.Version, edit("Renamed")))
	if edited.Version != v.Version+1 || edited.Outbound.GateJumps == nil || *edited.Outbound.GateJumps != 9 || edited.Inbound.GateJumps != nil || edited.Inbound.WormholeCrossings != nil {
		t.Fatalf("edited %+v", edited)
	}
	if _, err := r.svc.Edit(bg, r.a, v.ID, v.Version, edit("Late")); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if got := must(r.svc.Get(bg, r.a, v.ID)); got.Name != "Renamed" {
		t.Fatalf("name %q", got.Name)
	}
}

func TestANewTripIsAnEmptyDraftAtVersionOne(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
	if v.Version != 1 || v.Phase != domain.Draft || len(v.Lines) != 0 || len(v.Holds) != 0 || v.Exit != nil || len(v.ID) != 32 {
		t.Fatalf("trip %+v", v)
	}
	if list := must(r.svc.List(bg, r.a)); len(list) != 1 || list[0].ID != v.ID {
		t.Fatalf("list %+v", list)
	}
}

func TestAnExitReportGoesStaleAndANewReportFreshensIt(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
	report := application.ExitReport{Label: "K162 in Jita", Kind: application.ExitWormhole}
	v = must(r.svc.ReportExit(bg, r.a, v.ID, v.Version, report))
	if v.Exit == nil || v.Exit.Kind != application.ExitWormhole || v.Exit.State != domain.Fresh {
		t.Fatalf("exit %+v", v.Exit)
	}
	r.clk.Advance(2*time.Hour + time.Second)
	v = must(r.svc.Get(bg, r.a, v.ID))
	if v.Exit.State != domain.Stale {
		t.Fatalf("state %v", v.Exit.State)
	}
	v = must(r.svc.ReportExit(bg, r.a, v.ID, v.Version, report))
	if v.Exit.State != domain.Fresh || v.Exit.ReportedAt != r.clk.Now() {
		t.Fatalf("exit %+v", v.Exit)
	}
}

func TestCancelledHistoryDoesNotCountTowardTheOpenTripLimit(t *testing.T) {
	r := setup(t)
	for i := 0; i < application.MaxTrips; i++ {
		must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
	}
	if _, err := r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("the 201st open trip: %v", err)
	}
	list := must(r.svc.List(bg, r.a))
	must(r.svc.Cancel(bg, r.a, list[0].ID, list[0].Version))
	must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
}

func TestHoldsAreAddedListedAndRemovedWithTheVersionGuard(t *testing.T) {
	r := setup(t)
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
	v = must(r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "Cargo", CapacityMicroM3: 100_000_000}))
	cargo := v.Holds[0].ID
	v = must(r.svc.AddHold(bg, r.a, v.ID, v.Version, application.HoldSpec{Name: "Gas hold", CapacityMicroM3: 5_000_000_000, Specialised: true, Accepted: []id.Type{25_268}}))
	if v.Version != 3 || len(v.Holds) != 2 {
		t.Fatalf("version %d holds %d", v.Version, len(v.Holds))
	}
	var gas application.HoldView
	for _, h := range v.Holds {
		if h.Name == "Gas hold" {
			gas = h
		}
	}
	if !gas.Specialised || len(gas.Accepted) != 1 || gas.Accepted[0] != 25_268 {
		t.Fatalf("gas hold %+v", gas)
	}
	if _, err := r.svc.RemoveHold(bg, r.a, v.ID, 1, cargo); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale removal: %v", err)
	}
	v = must(r.svc.RemoveHold(bg, r.a, v.ID, v.Version, cargo))
	if len(v.Holds) != 1 || v.Holds[0].Name != "Gas hold" {
		t.Fatalf("holds %+v", v.Holds)
	}
}

func TestInvalidTextAndCapacityAreRejected(t *testing.T) {
	r := setup(t)
	if _, err := r.svc.Create(bg, r.a, application.NewTrip{Name: "  ", OriginLabel: "a", DestinationLabel: "b"}); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("blank name: %v", err)
	}
	v := must(r.svc.Create(bg, r.a, application.NewTrip{Name: "Run", OriginLabel: "a", DestinationLabel: "b"}))
	for name, spec := range map[string]application.HoldSpec{
		"zero capacity": {Name: "Cargo", CapacityMicroM3: 0},
		"line break":    {Name: "a\nb", CapacityMicroM3: 1},
	} {
		if _, err := r.svc.AddHold(bg, r.a, v.ID, v.Version, spec); !errors.As(err, new(application.Invalid)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A second change that read the same version waits for the first, then is refused.
func TestAChangeThatReadAStaleVersionWaitsForTheOpenOneAndIsRefused(t *testing.T) {
	r := setup(t)
	v := r.trip()
	first, err := r.conn.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Exec(bg, `UPDATE logistics_trips SET version = version + 1 WHERE trip_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() {
		_, err := r.svc.Edit(bg, r.a, v.ID, v.Version, application.TripEdit{Name: "Late", OriginLabel: "a", DestinationLabel: "b"})
		res <- err
	}()
	// The edit is blocked on the row the first transaction holds.
	for i := 0; ; i++ {
		if r.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0 {
			break
		}
		if i > 400 {
			t.Fatal("the second change never waited")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-res:
		t.Fatalf("finished before the first change committed: %v", err)
	default:
	}
	if err := first.Commit(bg); err != nil {
		t.Fatal(err)
	}
	if err := <-res; !errors.Is(err, application.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
}

// Confirmations.

func allocatedTrip(r *rig) application.TripView {
	r.inv.set(group(tritanium, char), 100)
	r.inv.set(group(pyerite, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 50))
	v = r.addLine(v, outbound(pyerite, char, 20))
	v = r.addLine(v, inbound(tritanium, 100, "plan:1"))
	return must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
}

func lineOf(v application.TripView, leg domain.Leg, t id.Type) string {
	for _, l := range v.Lines {
		if l.Leg == leg && l.TypeID == t {
			return l.ID
		}
	}
	panic("no such line")
}

func TestACancelledTripStaysOpenUntilEveryCollectedUnitIsResolved(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	picked := lineOf(v, domain.Outbound, tritanium)
	must(r.svc.Collect(bg, r.a, picked, 0, 50, application.Web))
	v = must(r.svc.Get(bg, r.a, v.ID))
	v = must(r.svc.Cancel(bg, r.a, v.ID, v.Version))
	if _, err := r.svc.Collect(bg, r.a, lineOf(v, domain.Outbound, pyerite), 0, 20, application.Web); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("collect after cancel: %v", err)
	}
	l := inbound(tritanium, 1, "x")
	l.HoldID = v.Holds[0].ID
	if _, err := r.svc.AddLine(bg, r.a, v.ID, v.Version, l); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("add a line after cancel: %v", err)
	}
	must(r.svc.Deliver(bg, r.a, picked, 0, 10, application.Web))
	must(r.svc.Resolve(bg, r.a, picked, 0, 30, false, application.Web))
	if still := must(r.svc.Get(bg, r.a, v.ID)); !still.CustodyOpen {
		t.Fatal("custody closed with 10 units unresolved")
	}
	done := must(r.svc.Resolve(bg, r.a, picked, 0, 10, true, application.Discord))
	if done.CustodyOpen || done.Phase != domain.Cancelled {
		t.Fatalf("custody %v phase %v", done.CustodyOpen, done.Phase)
	}
	var got application.LineView
	for _, l := range done.Lines {
		if l.ID == picked {
			got = l
		}
	}
	if got.Delivered != 10 || got.Returned != 30 || got.Lost != 10 {
		t.Fatalf("line %+v", got)
	}
	if repeat := must(r.svc.Resolve(bg, r.a, picked, 0, 30, false, application.Web)); repeat.Version != done.Version {
		t.Fatal("repeating a resolution changed the trip")
	}
	if _, err := r.svc.Resolve(bg, r.a, picked, 10, 11, true, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("resolving more than was collected: %v", err)
	}
}

func TestAnOutboundLineIsCollectedAllAtOnceAndOnlyWhenAllocated(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	line := lineOf(v, domain.Outbound, tritanium)
	for _, n := range []uint64{20, 51} {
		if _, err := r.svc.Collect(bg, r.a, line, 0, n, application.Web); !errors.As(err, new(application.Invalid)) {
			t.Errorf("collect %d of 50: %v", n, err)
		}
	}
	r.inv.set(group(pyerite, char), 100)
	late := outbound(pyerite, char, 5)
	late.HoldID = v.Holds[0].ID
	v = must(r.svc.AddLine(bg, r.a, v.ID, v.Version, late))
	var fresh string
	for _, l := range v.Lines {
		if !l.Allocated {
			fresh = l.ID
		}
	}
	var blocked application.Blocked
	if _, err := r.svc.Collect(bg, r.a, fresh, 0, 5, application.Web); !errors.As(err, &blocked) || !contains(string(blocked), "Allocate") {
		t.Fatalf("a line added after allocation: %v", err)
	}
	if r.inv.count(inventory.Consumed) != 0 {
		t.Fatal("stock was consumed by a refused pickup")
	}
}

func TestAPartialReturnDeliveryLeavesTheBalanceOpen(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	back := lineOf(v, domain.Return, tritanium)
	must(r.svc.Collect(bg, r.a, back, 0, 100, application.Web))
	must(r.svc.Collect(bg, r.a, lineOf(v, domain.Outbound, tritanium), 0, 50, application.Web))
	must(r.svc.Collect(bg, r.a, lineOf(v, domain.Outbound, pyerite), 0, 20, application.Web))
	v = must(r.svc.Deliver(bg, r.a, back, 0, 60, application.Web))
	if v.Phase != domain.PartiallyDelivered {
		t.Fatalf("phase %v", v.Phase)
	}
	s := must(r.svc.List(bg, r.a))[0]
	if s.InCustody != 40+50+20 || s.ToCollect != 0 {
		t.Fatalf("in custody %d to collect %d", s.InCustody, s.ToCollect)
	}
}

func TestCancelIsGuardedAndCollectingDeliveringAndCancellingSurviveADispatchPause(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	if _, err := r.svc.Cancel(bg, r.a, v.ID, v.Version-1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("stale cancel: %v", err)
	}
	if _, err := r.svc.Cancel(bg, r.b, v.ID, v.Version); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("other workspace: %v", err)
	}
	paused := r.service(false)
	back := lineOf(v, domain.Return, tritanium)
	must(paused.Collect(bg, r.a, back, 0, 10, application.Discord))
	must(paused.Deliver(bg, r.a, back, 0, 10, application.Discord))
	v = must(paused.Get(bg, r.a, v.ID))
	if v.DispatchEnabled {
		t.Fatal("the view claims dispatch is enabled")
	}
	cancelled := must(paused.Cancel(bg, r.a, v.ID, v.Version))
	if cancelled.Phase != domain.Cancelled {
		t.Fatalf("phase %v", cancelled.Phase)
	}
	if _, err := paused.Allocate(bg, r.a, v.ID, cancelled.Version); !errors.Is(err, application.ErrPaused) {
		t.Fatalf("allocate while paused: %v", err)
	}
}

func TestNothingCanBeDeliveredThatWasNotCollected(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	back := lineOf(v, domain.Return, tritanium)
	if _, err := r.svc.Deliver(bg, r.a, back, 0, 1, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("nothing collected: %v", err)
	}
	must(r.svc.Collect(bg, r.a, back, 0, 30, application.Web))
	if _, err := r.svc.Deliver(bg, r.a, back, 0, 31, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("31 of 30 collected: %v", err)
	}
}

func TestTwoConfirmationsAtOnceHaveOneEffect(t *testing.T) {
	r := setup(t)
	v := allocatedTrip(r)
	back := lineOf(v, domain.Return, tritanium)
	must(r.svc.Collect(bg, r.a, back, 0, 100, application.Web))
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.svc.Deliver(bg, r.a, back, 0, 40, application.Web)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Errorf("a repeated confirmation of the same total must succeed: %v", err)
		}
	}
	got := must(r.svc.Get(bg, r.a, v.ID))
	if l := got.Lines[len(got.Lines)-1]; l.Delivered != 40 {
		t.Fatalf("delivered %d, want 40", l.Delivered)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_events WHERE kind = 'delivered'`); n != 1 {
		t.Fatalf("%d delivery events", n)
	}
}

// Erasure and the console.

func TestRemovingACharacterTouchesNoOtherWorkspaceThatHoldsTheSameCharacter(t *testing.T) {
	r := setup(t)
	r.seed(wsA)
	r.seed(wsB)
	before := r.rows(wsB)
	if err := application.NewEraser(r.store).CharacterRemoved(bg, workspace(wsA), id.NewCharacter(char)); err != nil {
		t.Fatal(err)
	}
	after := r.rows(wsB)
	for tbl, n := range before {
		if after[tbl] != n {
			t.Fatalf("%s of the other workspace went from %d to %d rows", tbl, n, after[tbl])
		}
	}
}

func TestSuggestionsDoNotDeductStockAlreadyReservedByTheTrip(t *testing.T) {
	r := setup(t)
	v := twoLines(r)
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	g := group(tritanium, char)
	svc := r.serviceWithLines([]application.StockLine{{Group: g, Available: 60}})
	got := must(svc.Suggestions(bg, r.a, v.ID))
	if len(got) != 1 || got[0].Available != 60 || got[0].Fits == nil || *got[0].Fits != 50 {
		t.Fatalf("suggestions %+v", got)
	}
}

func TestSuggestionsOfAnotherWorkspacesTripAreNotFound(t *testing.T) {
	r := setup(t)
	v := r.trip()
	if _, err := r.svc.Suggestions(bg, r.b, v.ID); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
