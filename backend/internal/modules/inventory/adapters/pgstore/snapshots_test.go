package pgstore_test

import (
	"context"
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

func commit(ws id.Workspace, ch id.Character, at clock.Millis, observed *clock.Millis, groups ...domain.StockGroup) application.SnapshotCommit {
	return application.SnapshotCommit{Workspace: ws, Character: ch, Now: at, ObservedAt: observed, Groups: groups}
}

func TestCommitReplacesTheSnapshotAndKeepsExactlyOnePrevious(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	for i, qty := range []uint64{100, 120, 150} {
		if err := r.store.Commit(ctx, commit(ws, alice, t0+clock.Millis(i)*1000, nil, grp(jita, trit, qty))); err != nil {
			t.Fatal(err)
		}
	}
	s, err := r.store.Overview(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Current) != 1 || s.Current[0].Group.Eligible != 150 || len(s.Previous) != 1 || s.Previous[0].Group.Eligible != 120 || !s.HasPrevious[alice] {
		t.Fatalf("current %+v previous %+v", s.Current, s.Previous)
	}
	if got := r.count("inventory_snapshots", ws); got != 2 {
		t.Fatalf("a third sync keeps the latest and one earlier snapshot only, found %d", got)
	}
	if len(s.Snapshots) != 1 || s.Snapshots[0].CommittedAt != t0+2000 || s.Snapshots[0].ObservedAt != nil {
		t.Fatalf("snapshot meta: %+v", s.Snapshots)
	}
}

func TestACommitThatFailsHalfWayChangesNothing(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 100))); err != nil {
		t.Fatal(err)
	}
	// The same group twice breaks the primary key after the old snapshot was already demoted.
	err := r.store.Commit(ctx, commit(ws, alice, t0+1000, nil, grp(jita, trit, 1), grp(jita, trit, 2)))
	if err == nil {
		t.Fatal("a duplicate group was accepted")
	}
	s, err := r.store.Overview(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Current) != 1 || s.Current[0].Group.Eligible != 100 || s.HasPrevious[alice] || r.count("inventory_snapshots", ws) != 1 {
		t.Fatalf("the failed commit left %+v / %+v", s.Current, s.Previous)
	}
	// A quantity that does not fit the database never reaches it.
	huge := grp(jita, trit, math.MaxUint64)
	if err := r.store.Commit(ctx, commit(ws, alice, t0+2000, nil, huge)); err == nil {
		t.Fatal("an out-of-range quantity was accepted")
	}
}

func TestACommitForAWorkspaceThatIsGoneSaysSo(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	if _, err := r.raw.Exec(context.Background(), `DELETE FROM accounts_workspaces WHERE workspace_id = $1`, ws.String()); err != nil {
		t.Fatal(err)
	}
	err := r.store.Commit(context.Background(), commit(ws, alice, t0, nil, grp(jita, trit, 1)))
	if !errors.Is(err, application.ErrWorkspaceGone) {
		t.Fatalf("%v", err)
	}
}

func TestSnapshotsOfDifferentCharactersAndWorkspacesAreIndependent(t *testing.T) {
	r := newRig(t)
	a, b := r.workspace(), r.workspace()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(r.store.Commit(ctx, commit(a, alice, t0, nil, grp(jita, trit, 10))))
	must(r.store.Commit(ctx, commit(a, bob, t0, nil, grp(amarr, trit, 20))))
	must(r.store.Commit(ctx, commit(b, alice, t0, nil, grp(jita, trit, 99))))
	must(r.store.Commit(ctx, commit(a, alice, t0+1, nil, grp(jita, trit, 11))))
	sa, _ := r.store.Overview(ctx, a)
	sb, _ := r.store.Overview(ctx, b)
	if len(sa.Current) != 2 || sa.HasPrevious[bob] || !sa.HasPrevious[alice] {
		t.Fatalf("workspace a: %+v", sa)
	}
	if len(sb.Current) != 1 || sb.Current[0].Group.Eligible != 99 || len(sb.Previous) != 0 {
		t.Fatalf("workspace b: %+v", sb)
	}
}

func TestEveryRootKindAndCategoryCountSurvivesTheRoundTrip(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	groups := []domain.StockGroup{
		{RootLocationID: jita, RootKind: domain.RootStation, TypeID: trit, Eligible: 1, Assembled: 2, Fitted: 3, Hold: 4, NonTransferable: 5, Unresolved: 6},
		{RootLocationID: 30000142, RootKind: domain.RootSolarSystem, TypeID: trit, Eligible: 7},
		{RootLocationID: 1_030_000_000_001, RootKind: domain.RootOther, TypeID: pye, Hold: 8},
		{RootLocationID: 4242, RootKind: domain.RootMissing, TypeID: pye, Unresolved: 9},
	}
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, groups...)); err != nil {
		t.Fatal(err)
	}
	s, err := r.store.Overview(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	got := map[[3]uint64]domain.StockGroup{}
	for _, cg := range s.Current {
		got[[3]uint64{cg.Group.RootLocationID, uint64(cg.Group.RootKind), uint64(cg.Group.TypeID)}] = cg.Group
	}
	for _, want := range groups {
		if g := got[[3]uint64{want.RootLocationID, uint64(want.RootKind), uint64(want.TypeID)}]; g != want {
			t.Fatalf("group %+v came back as %+v", want, g)
		}
	}
}

func TestTheLatestObservationIsEsiTimeElseCommitTimeAndNeverAnotherWorkspace(t *testing.T) {
	r := newRig(t)
	ws, other := r.workspace(), r.workspace()
	ctx := context.Background()
	if _, found, err := r.store.LatestObservation(ctx, ws, alice); err != nil || found {
		t.Fatalf("no snapshot yet: %v %v", found, err)
	}
	observed := clock.Millis(900)
	if err := r.store.Commit(ctx, commit(ws, alice, 1000, &observed, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	if at, found, err := r.store.LatestObservation(ctx, ws, alice); err != nil || !found || at != 900 {
		t.Fatalf("esi time: %v %v %v", at, found, err)
	}
	if err := r.store.Commit(ctx, commit(ws, alice, 2000, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	if at, _, _ := r.store.LatestObservation(ctx, ws, alice); at != 2000 {
		t.Fatalf("commit time: %v", at)
	}
	if _, found, _ := r.store.LatestObservation(ctx, other, alice); found {
		t.Fatal("another workspace's character was observed")
	}
}

func TestOverviewCarriesTheSkippedCountAndEsiTime(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	observed := clock.Millis(5)
	c := commit(ws, alice, 10, &observed, grp(jita, trit, 1))
	c.SkippedInvalid = 3
	if err := r.store.Commit(ctx, c); err != nil {
		t.Fatal(err)
	}
	s, _ := r.store.Overview(ctx, ws)
	m := s.Snapshots[0]
	if m.SkippedInvalid != 3 || m.ObservedAt == nil || *m.ObservedAt != 5 || m.CommittedAt != 10 || m.Character != alice {
		t.Fatalf("%+v", m)
	}
}

func reserve(t *testing.T, svc *application.Service, ws id.Workspace, key string, g inventory.GroupKey, qty uint64) (inventory.Reservation, error) {
	t.Helper()
	return svc.Reserve(context.Background(), as(ws), inventory.ReserveRequest{IdempotencyKey: key, OwnerRef: "plan:1", Group: g, Quantity: qty})
}

func TestPurgeCharacterDropsItsSnapshotsOnly(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	svc := application.New(r.store, clock.NewManual(t0), id.Random{}, application.Options{ReservationsEnabled: true})
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	_ = r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10)))
	_ = r.store.Commit(ctx, commit(ws, bob, t0, nil, grp(jita, trit, 10)))
	if _, err := reserve(t, svc, ws, "k1", g, 4); err != nil {
		t.Fatal(err)
	}
	if err := r.store.PurgeCharacter(ctx, ws, alice); err != nil {
		t.Fatal(err)
	}
	s, _ := r.store.Overview(ctx, ws)
	if len(s.Current) != 1 || s.Current[0].Character != bob {
		t.Fatalf("after the purge: %+v", s.Current)
	}
	if r.count("inventory_reservations", ws) != 1 {
		t.Fatal("a disconnect is not a removal: the hold stays")
	}
	if err := r.store.PurgeCharacter(ctx, ws, alice); err != nil {
		t.Fatalf("purging twice: %v", err)
	}
}

func TestRemoveCharacterDropsSnapshotsAndHoldsAndKeepsManualStock(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	svc := application.New(r.store, clock.NewManual(t0), id.Random{}, application.Options{ReservationsEnabled: true})
	_ = r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10)))
	_ = r.store.Commit(ctx, commit(ws, bob, t0, nil, grp(jita, trit, 10)))
	if _, err := r.store.AddManual(ctx, ws, application.ManualEntry{LocationID: jita, TypeID: trit, Quantity: 5, Author: "web", CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	ga := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	gb := inventory.GroupKey{Source: inventory.CharacterSource(bob), LocationID: jita, TypeID: trit}
	gm := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: jita, TypeID: trit}
	for i, g := range []inventory.GroupKey{ga, gb, gm} {
		if _, err := reserve(t, svc, ws, string(rune('a'+i)), g, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.RemoveCharacter(ctx, ws, alice); err != nil {
		t.Fatal(err)
	}
	if r.count("inventory_snapshots", ws) != 1 || r.count("inventory_reservations", ws) != 2 || r.count("inventory_manual_stock", ws) != 1 {
		t.Fatalf("snapshots %d reservations %d manual %d", r.count("inventory_snapshots", ws), r.count("inventory_reservations", ws), r.count("inventory_manual_stock", ws))
	}
	if err := r.store.RemoveCharacter(ctx, ws, alice); err != nil {
		t.Fatalf("removing twice: %v", err)
	}
}

// fill puts stock of every kind into a workspace.
func fill(t *testing.T, r *rig, ws id.Workspace, chars ...id.Character) {
	t.Helper()
	ctx := context.Background()
	svc := application.New(r.store, clock.NewManual(t0), id.Random{}, application.Options{ReservationsEnabled: true})
	for _, c := range chars {
		if err := r.store.Commit(ctx, commit(ws, c, t0, nil, grp(jita, trit, 100))); err != nil {
			t.Fatal(err)
		}
		if err := r.store.Commit(ctx, commit(ws, c, t0+1, nil, grp(jita, trit, 100))); err != nil {
			t.Fatal(err)
		}
		if _, err := reserve(t, svc, ws, "k"+strconv.FormatUint(c.Get(), 10), inventory.GroupKey{Source: inventory.CharacterSource(c), LocationID: jita, TypeID: trit}, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.store.AddManual(ctx, ws, application.ManualEntry{LocationID: jita, TypeID: trit, Quantity: 5, Author: "web", CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetAlias(ctx, ws, jita, "Home", t0); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetFloor(ctx, ws, trit, 3, t0); err != nil {
		t.Fatal(err)
	}
}

var inventoryTables = []string{"inventory_snapshots", "inventory_manual_stock", "inventory_aliases", "inventory_floors", "inventory_reservations"}

// TestErasingOneWorkspaceLeavesTheOtherUntouched is the two-workspace deletion proof for inventory.
func TestErasingOneWorkspaceLeavesTheOtherUntouched(t *testing.T) {
	r := newRig(t)
	a, b := r.workspace(), r.workspace()
	ctx := context.Background()
	fill(t, r, a, alice, bob)
	fill(t, r, b, alice)
	before := map[string]int{}
	for _, tb := range inventoryTables {
		before[tb] = r.count(tb, b)
		if before[tb] == 0 {
			t.Fatalf("test setup: workspace b has no rows in %s", tb)
		}
	}
	e := application.NewEraser(r.store)
	removed, err := e.EraseWorkspace(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	// 4 snapshots, 1 manual, 1 alias, 1 floor, 2 reservations.
	if removed != 9 {
		t.Fatalf("removed %d rows", removed)
	}
	for _, tb := range inventoryTables {
		if n := r.count(tb, a); n != 0 {
			t.Fatalf("%s still has %d rows of the erased workspace", tb, n)
		}
		if n := r.count(tb, b); n != before[tb] {
			t.Fatalf("%s: the other workspace went from %d to %d rows", tb, before[tb], n)
		}
	}
	var groups int
	if err := r.raw.QueryRow(ctx, `SELECT COUNT(*) FROM inventory_groups g WHERE NOT EXISTS (SELECT 1 FROM inventory_snapshots s WHERE s.snapshot_id = g.snapshot_id)`).Scan(&groups); err != nil || groups != 0 {
		t.Fatalf("orphaned group rows: %d %v", groups, err)
	}
	if again, err := e.EraseWorkspace(ctx, a); err != nil || again != 0 {
		t.Fatalf("erasing twice: %d %v", again, err)
	}
}
