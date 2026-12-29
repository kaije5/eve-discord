package pgstore_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

func entry(loc uint64, qty uint64) application.ManualEntry {
	return application.ManualEntry{LocationID: loc, TypeID: trit, Quantity: qty, Author: "web", CreatedAt: t0, UpdatedAt: t0}
}

func TestManualStockIsOnePerPlaceAndItemAndGuardedByVersion(t *testing.T) {
	r := newRig(t)
	ws, other := r.workspace(), r.workspace()
	ctx := context.Background()
	e, err := r.store.AddManual(ctx, ws, entry(jita, 5))
	if err != nil || e.Version != 1 || len(e.ID) != 32 {
		t.Fatalf("add: %+v %v", e, err)
	}
	if _, err := r.store.AddManual(ctx, ws, entry(jita, 9)); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("a second entry for the same place and item: %v", err)
	}
	// The same place and item in another workspace is another entry.
	if _, err := r.store.AddManual(ctx, other, entry(jita, 9)); err != nil {
		t.Fatal(err)
	}

	up, err := r.store.UpdateManual(ctx, ws, e.ID, 7, 1, "discord", t0+10)
	if err != nil || up.Quantity != 7 || up.Version != 2 || up.Author != "discord" || up.UpdatedAt != t0+10 || up.CreatedAt != t0 {
		t.Fatalf("update: %+v %v", up, err)
	}
	if _, err := r.store.UpdateManual(ctx, ws, e.ID, 8, 1, "web", t0+20); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("a stale version: %v", err)
	}
	if _, err := r.store.UpdateManual(ctx, other, e.ID, 8, 2, "web", t0+20); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("another workspace's entry is not found, not stale: %v", err)
	}
	if _, err := r.store.UpdateManual(ctx, ws, strings.Repeat("0", 32), 8, 1, "web", t0); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("a missing entry: %v", err)
	}
	if _, err := r.store.UpdateManual(ctx, ws, e.ID, 8, math.MaxUint64, "web", t0); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("a version no row can have: %v", err)
	}

	if err := r.store.DeleteManual(ctx, ws, e.ID, 1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("deleting a stale version: %v", err)
	}
	if err := r.store.DeleteManual(ctx, other, e.ID, 2); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("deleting another workspace's entry: %v", err)
	}
	if err := r.store.DeleteManual(ctx, ws, e.ID, math.MaxUint64); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("deleting with a version no row can have: %v", err)
	}
	if err := r.store.DeleteManual(ctx, ws, e.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := r.store.DeleteManual(ctx, ws, e.ID, 2); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
	if r.count("inventory_manual_stock", other) != 1 {
		t.Fatal("the other workspace's entry changed")
	}
}

func TestAWriteForAWorkspaceThatIsGoneIsNotFound(t *testing.T) {
	r := newRig(t)
	ghost := r.workspace()
	if _, err := r.raw.Exec(context.Background(), `DELETE FROM accounts_workspaces WHERE workspace_id = $1`, ghost.String()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := r.store.AddManual(ctx, ghost, entry(jita, 1)); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("add: %v", err)
	}
	if err := r.store.SetAlias(ctx, ghost, jita, "x", t0); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("alias: %v", err)
	}
	if err := r.store.SetFloor(ctx, ghost, trit, 1, t0); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("floor: %v", err)
	}
}

func TestAnOutOfRangeValueNeverReachesTheDatabase(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if _, err := r.store.AddManual(ctx, ws, entry(jita, math.MaxUint64)); err == nil {
		t.Fatal("quantity")
	}
	if _, err := r.store.AddManual(ctx, ws, entry(math.MaxUint64, 1)); err == nil {
		t.Fatal("location")
	}
	if err := r.store.SetAlias(ctx, ws, math.MaxUint64, "x", t0); err == nil {
		t.Fatal("alias location")
	}
	if err := r.store.ClearAlias(ctx, ws, math.MaxUint64); err == nil {
		t.Fatal("clear alias location")
	}
	if err := r.store.SetFloor(ctx, ws, trit, math.MaxUint64, t0); err == nil {
		t.Fatal("floor")
	}
	if _, err := r.store.UpdateManual(ctx, ws, strings.Repeat("a", 32), math.MaxUint64, 1, "web", t0); err == nil {
		t.Fatal("update quantity")
	}
}

func TestAliasesAreReplacedAndClearedIdempotently(t *testing.T) {
	r := newRig(t)
	ws, other := r.workspace(), r.workspace()
	ctx := context.Background()
	for _, name := range []string{"Home", "Main hangar"} {
		if err := r.store.SetAlias(ctx, ws, jita, name, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.SetAlias(ctx, other, jita, "Elsewhere", t0); err != nil {
		t.Fatal(err)
	}
	got, err := r.store.Aliases(ctx, ws)
	if err != nil || len(got) != 1 || got[jita] != "Main hangar" {
		t.Fatalf("%v %v", got, err)
	}
	for i := 0; i < 2; i++ {
		if err := r.store.ClearAlias(ctx, ws, jita); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := r.store.Aliases(ctx, ws); len(got) != 0 {
		t.Fatalf("cleared alias is back: %v", got)
	}
	if got, _ := r.store.Aliases(ctx, other); got[jita] != "Elsewhere" {
		t.Fatalf("the other workspace's alias changed: %v", got)
	}
}

func TestFloorsAreSetReplacedAndClearedByZero(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	for _, q := range []uint64{10, 4} {
		if err := r.store.SetFloor(ctx, ws, trit, q, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.SetFloor(ctx, ws, pye, 2, t0); err != nil {
		t.Fatal(err)
	}
	s, _ := r.store.Overview(ctx, ws)
	if len(s.Floors) != 2 || s.FloorsByType[trit] != 4 || s.FloorsByType[pye] != 2 {
		t.Fatalf("%+v", s.Floors)
	}
	for i := 0; i < 2; i++ {
		if err := r.store.SetFloor(ctx, ws, trit, 0, t0); err != nil {
			t.Fatal(err)
		}
	}
	s, _ = r.store.Overview(ctx, ws)
	if len(s.Floors) != 1 || s.Floors[0].TypeID != pye {
		t.Fatalf("%+v", s.Floors)
	}
}

// TestOverviewShowsImportedAndManualStockHoldsAndFloorsFromOneRead covers imported and manual stock
// side by side with a hold on a group that the latest snapshot no longer contains.
func TestOverviewShowsImportedAndManualStockHoldsAndFloorsFromOneRead(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 100), grp(amarr, trit, 30))); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.AddManual(ctx, ws, entry(jita, 5)); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetFloor(ctx, ws, trit, 20, t0); err != nil {
		t.Fatal(err)
	}
	s, err := r.store.Overview(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Current) != 2 || len(s.Manual) != 1 || len(s.States) != 3 || s.FloorsByType[trit] != 20 {
		t.Fatalf("%+v", s)
	}
	for _, st := range s.States {
		if st.ObservedAt == 0 {
			t.Fatalf("a group without an observation time: %+v", st)
		}
	}
	// Stock of another workspace never shows.
	other := r.workspace()
	if o, _ := r.store.Overview(ctx, other); len(o.States) != 0 || len(o.Current) != 0 || len(o.Manual) != 0 {
		t.Fatalf("%+v", o)
	}
}

// namesOnly is a catalog that knows no item or station.
type namesOnly struct{}

func (namesOnly) ItemName(context.Context, id.Type) (string, bool, error)   { return "", false, nil }
func (namesOnly) StationName(context.Context, uint64) (string, bool, error) { return "", false, nil }
func (namesOnly) Volume(context.Context, id.Type) (uint64, bool, error)     { return 0, false, nil }

// A corporation structure is not in the character's own list: its hangar content points at an item id
// no row has, and a stack in a ship's cargo does the same. The hangar stack is available at the
// structure under the owner's alias and can be held once; the cargo stack is never available.
func TestStockInAnUnlistedStructureIsAvailableAtItsAliasAndReservedOnce(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	const missing = uint64(1_048_286_371_646)
	row := func(item, qty uint64, flag string) domain.AssetRow {
		return domain.AssetRow{ItemID: item, TypeID: trit, Quantity: qty, LocationID: missing, LocationKind: domain.LocationItem, Flag: flag}
	}
	resolved, _ := domain.Resolve([]domain.AssetRow{row(1, 100, "Hangar"), row(2, 7, "Cargo")}, nil)
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, domain.Group(resolved)...)); err != nil {
		t.Fatal(err)
	}
	console := application.NewConsole(r.store, namesOnly{}, clock.NewManual(t0+1), true)
	if err := console.SetAlias(ctx, as(ws), missing, "Muncher"); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: missing, TypeID: trit}
	if _, err := reserve(t, svc, ws, "once", g, 60); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(t, svc, ws, "once", g, 60); err != nil {
		t.Fatalf("a replay of the same request: %v", err)
	}
	ov, err := console.Overview(ctx, as(ws))
	if err != nil || len(ov.Lines) != 1 {
		t.Fatalf("%+v %v", ov.Lines, err)
	}
	l := ov.Lines[0]
	if l.LocationLabel == nil || *l.LocationLabel != "Muncher" || l.Class != domain.ClassOther {
		t.Fatalf("label and class: %+v", l)
	}
	if l.Eligible != 100 || l.Unresolved != 7 || l.Reserved != 60 || l.Available != 40 {
		t.Fatalf("numbers: %+v", l)
	}
}
