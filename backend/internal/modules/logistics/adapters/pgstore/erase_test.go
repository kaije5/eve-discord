package pgstore_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

// seed gives workspace a trip with holds, an allocated outbound line, a return line, custody
// events and a queued release, so every logistics table has rows.
func (r *rig) seed(who string) application.TripView {
	r.t.Helper()
	a := r.a
	if who == wsB {
		a = r.b
	}
	r.inv.set(group(tritanium, char), 1000)
	v := must(r.svc.Create(bg, a, application.NewTrip{Name: "Run", OriginLabel: "Jita", DestinationLabel: "Home"}))
	v = must(r.svc.AddHold(bg, a, v.ID, v.Version, application.HoldSpec{Name: "Bay", CapacityMicroM3: 1_000_000,
		Specialised: true, Accepted: []id.Type{tritanium, pyerite}}))
	g := group(tritanium, char)
	v = must(r.svc.AddLine(bg, a, v.ID, v.Version, application.NewLine{Leg: "outbound", HoldID: v.Holds[0].ID, TypeID: tritanium, Quantity: 10, Source: &g}))
	v = must(r.svc.AddLine(bg, a, v.ID, v.Version, application.NewLine{Leg: "return", HoldID: v.Holds[0].ID, TypeID: pyerite, Quantity: 5, RequirementRef: "plan:1"}))
	v = must(r.svc.Allocate(bg, a, v.ID, v.Version))
	v = must(r.svc.Collect(bg, a, v.Lines[1].ID, 0, 5, application.Web))
	r.exec(`INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, $2)`, who, "0000000000000000000000000000ffff")
	return v
}

func (r *rig) rows(ws string) map[string]int {
	r.t.Helper()
	out := map[string]int{}
	for _, tbl := range []string{"logistics_trips", "logistics_holds", "logistics_lines", "logistics_events", "logistics_pending_releases"} {
		out[tbl] = r.count(`SELECT COUNT(*) FROM `+tbl+` WHERE workspace_id = $1`, ws)
	}
	out["logistics_hold_types"] = r.count(`SELECT COUNT(*) FROM logistics_hold_types t JOIN logistics_holds h ON h.hold_id = t.hold_id WHERE h.workspace_id = $1`, ws)
	return out
}

func TestErasingOneWorkspaceLeavesTheOtherUntouched(t *testing.T) {
	r := setup(t)
	r.seed(wsA)
	vb := r.seed(wsB)
	beforeB := r.rows(wsB)
	for tbl, n := range r.rows(wsA) {
		if n == 0 {
			t.Fatalf("seed left %s empty", tbl)
		}
	}

	removed, err := application.NewEraser(r.store).EraseWorkspace(bg, workspace(wsA))
	if err != nil {
		t.Fatal(err)
	}
	// trips 1 + holds 1 + lines 2 + events 3 (allocated, collected, and the seed's none) + release 1.
	var want uint64
	for _, n := range []int{1, 1, 2, 2, 1} {
		want += uint64(n)
	}
	if removed != want {
		t.Fatalf("removed %d rows, want %d", removed, want)
	}
	for tbl, n := range r.rows(wsA) {
		if n != 0 {
			t.Fatalf("%s still holds %d rows of the erased workspace", tbl, n)
		}
	}
	afterB := r.rows(wsB)
	for tbl, n := range beforeB {
		if afterB[tbl] != n {
			t.Fatalf("%s of the other workspace went from %d to %d rows", tbl, n, afterB[tbl])
		}
	}
	// The survivor still works and the erased workspace sees nothing.
	if got := must(r.svc.Get(bg, r.b, vb.ID)); got.ID != vb.ID {
		t.Fatalf("trip = %+v", got)
	}
	// Erasing again is idempotent.
	if n, err := application.NewEraser(r.store).EraseWorkspace(bg, workspace(wsA)); err != nil || n != 0 {
		t.Fatalf("second erase: %d, %v", n, err)
	}
}

func TestAWorkspaceDeletionRacingWritesLeavesNoRows(t *testing.T) {
	r := setup(t)
	r.seed(wsA)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Errors are expected once the workspace is gone; only the end state matters.
			_, _ = r.svc.Create(bg, r.a, application.NewTrip{Name: "late", OriginLabel: "a", DestinationLabel: "b"})
		}()
	}
	if _, err := application.NewEraser(r.store).EraseWorkspace(bg, workspace(wsA)); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	// Whatever a late create managed to commit before the erase is removed by a second pass: the
	// account deletion runs the eraser until the workspace row itself is gone.
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for tbl, n := range r.rows(wsA) {
		if n != 0 {
			t.Fatalf("%s holds %d rows of a deleted workspace", tbl, n)
		}
	}
}

func TestRemovingACharacterDropsItsUncollectedLinesAndKeepsCustody(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	r.inv.set(group(pyerite, otherChar), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 10))
	v = r.addLine(v, outbound(pyerite, otherChar, 10))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	v = must(r.svc.Collect(bg, r.a, v.Lines[0].ID, 0, 10, application.Web))
	collected := v.Lines[0].ID

	// Removing the character that has not been collected from changes nothing but the version.
	if err := application.NewEraser(r.store).CharacterRemoved(bg, workspace(wsA), id.NewCharacter(char)); err != nil {
		t.Fatal(err)
	}
	got := must(r.svc.Get(bg, r.a, v.ID))
	if len(got.Lines) != 2 || got.Version != v.Version {
		t.Fatalf("a collected line was dropped: %d lines, version %d→%d", len(got.Lines), v.Version, got.Version)
	}
	if err := application.NewEraser(r.store).CharacterRemoved(bg, workspace(wsA), id.NewCharacter(otherChar)); err != nil {
		t.Fatal(err)
	}
	got = must(r.svc.Get(bg, r.a, v.ID))
	if len(got.Lines) != 1 || got.Lines[0].ID != collected || got.Version != v.Version+1 {
		t.Fatalf("lines %d, version %d→%d", len(got.Lines), v.Version, got.Version)
	}
	if !got.CustodyOpen {
		t.Fatal("collected goods left custody")
	}
}

func TestRemovingAHoldNeedsItToBeEmpty(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = r.addLine(v, inbound(tritanium, 5, "plan:1"))
	hold := v.Holds[0].ID
	if _, err := r.svc.RemoveHold(bg, r.a, v.ID, v.Version, hold); !errors.As(err, new(application.Blocked)) {
		t.Fatalf("remove a used hold: %v", err)
	}
	v = must(r.svc.RemoveLine(bg, r.a, v.ID, v.Version, v.Lines[0].ID))
	v = must(r.svc.RemoveHold(bg, r.a, v.ID, v.Version, hold))
	if len(v.Holds) != 0 {
		t.Fatalf("holds = %+v", v.Holds)
	}
	if _, err := r.svc.RemoveHold(bg, r.a, v.ID, v.Version, hold); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("remove it again: %v", err)
	}
}

func TestGoodsCanBeMarkedLostAndCountAsResolved(t *testing.T) {
	r := setup(t)
	v := r.trip()
	v = r.addLine(v, inbound(tritanium, 10, "plan:1"))
	line := v.Lines[0].ID
	must(r.svc.Collect(bg, r.a, line, 0, 10, application.Web))
	must(r.svc.Deliver(bg, r.a, line, 0, 6, application.Web))
	if _, err := r.svc.Resolve(bg, r.a, line, 0, 5, true, application.Web); !errors.As(err, new(application.Invalid)) {
		t.Fatalf("resolve more than is left: %v", err)
	}
	v = must(r.svc.Resolve(bg, r.a, line, 0, 4, true, application.Discord))
	if v.CustodyOpen || v.Lines[0].Lost != 4 || v.Phase != "reconciled" {
		t.Fatalf("phase %v custody %v lost %d", v.Phase, v.CustodyOpen, v.Lines[0].Lost)
	}
	last := v.History[len(v.History)-1]
	if last.Kind != application.EventLost || last.TotalAfter != 4 || last.Channel != application.Discord {
		t.Fatalf("last event = %+v", last)
	}
}
