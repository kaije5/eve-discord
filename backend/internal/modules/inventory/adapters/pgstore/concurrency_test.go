package pgstore_test

// Races the transactions of the store must survive, on a real database: the same action sent many
// times at once, a workspace erased while holds are being made, and syncs landing while stock is
// being reserved. The Rust suite had the same three cases (modules/inventory concurrency_tests).

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

func TestTheSameRequestSentManyTimesAtOnceReservesOnce(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	const copies = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	ids := make([]string, copies)
	for i := 0; i < copies; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := reserve(t, svc, ws, "same-key", g, 4)
			if err != nil {
				t.Errorf("copy %d: %v", i, err)
				return
			}
			ids[i] = res.ID.String()
		}()
	}
	close(start)
	wg.Wait()
	for _, got := range ids {
		if got == "" || got != ids[0] {
			t.Fatalf("every copy must get the one reservation: %v", ids)
		}
	}
	if n := r.count("inventory_reservations", ws); n != 1 {
		t.Fatalf("%d reservations written, want 1", n)
	}
	if av, err := svc.Available(ctx, as(ws), g); err != nil || av.Reserved != 4 {
		t.Fatalf("%+v %v", av, err)
	}
	// The same key for a different request is refused, never merged.
	if _, err := reserve(t, svc, ws, "same-key", g, 5); !errors.Is(err, inventory.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if av, _ := svc.Available(ctx, as(ws), g); av.Reserved != 4 {
		t.Fatalf("a refused request changed the holds: %+v", av)
	}
}

func TestErasingAWorkspaceWhileHoldsAreBeingMadeLeavesNothingBehind(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 1000))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Either the hold lands before the erase (and is erased) or the workspace is gone and the
			// hold finds no stock; nothing else may happen.
			_, err := reserve(t, svc, ws, "k"+strconv.Itoa(i), g, 1)
			var ins *inventory.InsufficientError
			if err != nil && !errors.As(err, &ins) {
				t.Errorf("hold %d: %v", i, err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if _, err := r.store.EraseWorkspace(ctx, ws); err != nil {
			t.Errorf("erase: %v", err)
		}
		// The accounts layer deletes the workspace row after its erasers have run.
		if _, err := r.raw.Exec(ctx, `DELETE FROM accounts_workspaces WHERE workspace_id = $1`, ws.String()); err != nil {
			t.Errorf("delete workspace: %v", err)
		}
	}()
	close(start)
	wg.Wait()
	for _, table := range []string{"inventory_snapshots", "inventory_reservations", "inventory_manual_stock", "inventory_aliases", "inventory_floors"} {
		if n := r.count(table, ws); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
}

func TestSyncsLandingWhileStockIsReservedKeepOneCurrentSnapshotAndNeverOversell(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := uint64(0)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := reserve(t, svc, ws, "r"+strconv.Itoa(i), g, 2)
			var ins *inventory.InsufficientError
			switch {
			case err == nil:
				mu.Lock()
				won += 2
				mu.Unlock()
			case !errors.As(err, &ins):
				t.Errorf("hold %d: %v", i, err)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Every sync still sees ten units: the stock is never oversold against it.
			if err := r.store.Commit(ctx, commit(ws, alice, t0+clock.Millis(10+i), nil, grp(jita, trit, 10))); err != nil {
				t.Errorf("sync %d: %v", i, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	var current int
	if err := r.raw.QueryRow(ctx, `SELECT COUNT(*) FROM inventory_snapshots WHERE workspace_id = $1 AND character_id = $2 AND is_current = 1`,
		ws.String(), int64(alice.Get())).Scan(&current); err != nil || current != 1 {
		t.Fatalf("%d current snapshots: %v", current, err)
	}
	if total := r.count("inventory_snapshots", ws); total != 2 {
		t.Fatalf("%d snapshots kept, want the latest and one previous", total)
	}
	if won > 10 {
		t.Fatalf("%d units reserved of 10", won)
	}
	if av, err := svc.Available(ctx, as(ws), g); err != nil || av.Reserved != won || av.Eligible != 10 {
		t.Fatalf("%+v %v (won %d)", av, err, won)
	}
}

func TestAReleasedUnitHasExactlyOneNewHolderWhenTheTakerRacesTheRelease(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 1))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	first, err := reserve(t, svc, ws, "a", g, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ins *inventory.InsufficientError
	if _, err := reserve(t, svc, ws, "b", g, 1); !errors.As(err, &ins) || ins.Available != 0 {
		t.Fatalf("the only unit is held: %v", err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var raced error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if err := svc.Release(ctx, as(ws), first.ID); err != nil {
			t.Errorf("release: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		_, raced = reserve(t, svc, ws, "c", g, 1)
	}()
	close(start)
	wg.Wait()
	_, again := reserve(t, svc, ws, "d", g, 1)
	holders := 0
	for _, err := range []error{raced, again} {
		if err == nil {
			holders++
		} else if !errors.As(err, &ins) {
			t.Fatalf("%v", err)
		}
	}
	if holders != 1 {
		t.Fatalf("the one released unit has %d new holders", holders)
	}
	var active int
	if err := r.raw.QueryRow(ctx, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1 AND state = 'active'`, ws.String()).Scan(&active); err != nil || active != 1 {
		t.Fatalf("%d active holds: %v", active, err)
	}
}

func TestRemovingACharacterWhileHoldsAreBeingMadeLeavesNoHoldBehind(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 50))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := reserve(t, svc, ws, "c"+strconv.Itoa(i), g, 1)
			var ins *inventory.InsufficientError
			if err != nil && !errors.As(err, &ins) {
				t.Errorf("hold %d: %v", i, err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := r.store.RemoveCharacter(ctx, ws, alice); err != nil {
			t.Errorf("remove: %v", err)
		}
	}()
	close(start)
	wg.Wait()
	// A hold that won after the removal would point at stock that is gone; the removal and every hold
	// take the workspace lock in turn, so a later hold finds no stock to reserve.
	if n := r.count("inventory_reservations", ws); n != 0 {
		t.Fatalf("%d holds outlive their character", n)
	}
	if n := r.count("inventory_snapshots", ws); n != 0 {
		t.Fatalf("%d snapshots outlive their character", n)
	}
}

func TestManualStockIsReservableAsItsOwnSourceAndAnotherWorkspacesStockIsNot(t *testing.T) {
	r := newRig(t)
	ws, other := r.workspace(), r.workspace()
	ctx := context.Background()
	if _, err := r.store.AddManual(ctx, ws, entry(jita, 25)); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	manual := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: jita, TypeID: trit}
	if _, err := reserve(t, svc, ws, "m", manual, 20); err != nil {
		t.Fatal(err)
	}
	if av, err := svc.Available(ctx, as(ws), manual); err != nil || av.Available != 5 {
		t.Fatalf("%+v %v", av, err)
	}
	// A character's group at the same place is a different group with nothing in it.
	char := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	if av, err := svc.Available(ctx, as(ws), char); err != nil || av.Eligible != 0 {
		t.Fatalf("%+v %v", av, err)
	}
	var ins *inventory.InsufficientError
	if _, err := reserve(t, svc, other, "m", manual, 1); !errors.As(err, &ins) || ins.Available != 0 {
		t.Fatalf("another workspace's stock must not be reservable: %v", err)
	}
}

func TestAFloorProtectsStockFromNewReservations(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetFloor(ctx, ws, trit, 4, t0); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	var ins *inventory.InsufficientError
	if _, err := reserve(t, svc, ws, "too-much", g, 7); !errors.As(err, &ins) || ins.Available != 6 {
		t.Fatalf("a hold into the floor: %v", err)
	}
	if _, err := reserve(t, svc, ws, "fits", g, 6); err != nil {
		t.Fatalf("a hold that leaves the floor: %v", err)
	}
}

func TestManualStockConsumedAtTheMillisecondOfItsUpdateStaysDeducted(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	clk := clock.NewManual(t0 + 5)
	svc := service(r, clk)
	e, err := r.store.AddManual(ctx, ws, entry(jita, 10))
	if err != nil {
		t.Fatal(err)
	}
	manual := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: jita, TypeID: trit}
	res, err := reserve(t, svc, ws, "m", manual, 4)
	if err != nil {
		t.Fatal(err)
	}
	clk.Set(t0 + 10)
	if err := svc.Consume(ctx, as(ws), res.ID); err != nil {
		t.Fatal(err)
	}
	// The owner re-counts the stack in the same millisecond: it may still include the used goods.
	if _, err := r.store.UpdateManual(ctx, ws, e.ID, 10, e.Version, "web", t0+10); err != nil {
		t.Fatal(err)
	}
	if av, err := svc.Available(ctx, as(ws), manual); err != nil || av.Available != 6 {
		t.Fatalf("at the same millisecond: %+v %v", av, err)
	}
	// A strictly later count has seen the goods leave.
	if _, err := r.store.UpdateManual(ctx, ws, e.ID, 6, e.Version+1, "web", t0+11); err != nil {
		t.Fatal(err)
	}
	if av, err := svc.Available(ctx, as(ws), manual); err != nil || av.Eligible != 6 || av.Reserved != 0 || av.Available != 6 {
		t.Fatalf("after a later count: %+v %v", av, err)
	}
}

func TestAnAliasOnAnUnresolvedPlaceSurvivesAResync(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	const structure = uint64(1_048_286_371_646)
	if err := r.store.SetAlias(ctx, ws, structure, "Muncher", t0); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := r.store.Commit(ctx, commit(ws, alice, t0+clock.Millis(i+1), nil, grp(structure, trit, 100))); err != nil {
			t.Fatal(err)
		}
	}
	s, err := r.store.Overview(ctx, ws)
	if err != nil || s.Aliases[structure] != "Muncher" {
		t.Fatalf("%v %v", s.Aliases, err)
	}
}
