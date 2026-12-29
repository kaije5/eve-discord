package pgstore_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
)

func service(r *rig, clk clock.Clock) *application.Service {
	return application.New(r.store, clk, id.Random{}, application.Options{ReservationsEnabled: true})
}

// TestManyRequestsForTheLastUnitsNeverOversell fires twenty-four requests of three units at stock
// of ten: exactly three of them can win, however the transactions interleave.
func TestManyRequestsForTheLastUnitsNeverOversell(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	const racers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	won := make([]bool, racers)
	var insufficient int
	var mu sync.Mutex
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := reserve(t, svc, ws, "race-"+strconv.Itoa(i), g, 3)
			var ins *inventory.InsufficientError
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won[i] = true
			case errors.As(err, &ins):
				insufficient++
			default:
				t.Errorf("racer %d: %v", i, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	wins := 0
	for _, w := range won {
		if w {
			wins++
		}
	}
	if wins != 3 || insufficient != racers-3 {
		t.Fatalf("%d won and %d were refused for stock that fits three requests", wins, insufficient)
	}
	av, err := svc.Available(ctx, as(ws), g)
	if err != nil || av.Reserved != 9 || av.Available != 1 {
		t.Fatalf("%+v %v", av, err)
	}
}

// TestAConsumedHoldStaysDeductedUntilAStrictlyNewerObservation is the observation-after-consumption
// proof on imported stock: the goods are used, the next sync may still count them.
func TestAConsumedHoldStaysDeductedUntilAStrictlyNewerObservation(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	clk := clock.NewManual(t0 + 100)
	svc := service(r, clk)
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	res, err := reserve(t, svc, ws, "use", g, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Consume(ctx, as(ws), res.ID); err != nil {
		t.Fatal(err)
	}
	avail := func() uint64 {
		t.Helper()
		av, err := svc.Available(ctx, as(ws), g)
		if err != nil {
			t.Fatal(err)
		}
		return av.Available
	}
	if got := avail(); got != 6 {
		t.Fatalf("right after consuming: %d", got)
	}
	// A sync that is not newer than the consumption may still count the used goods.
	if err := r.store.Commit(ctx, commit(ws, alice, t0+100, nil, grp(jita, trit, 10))); err != nil {
		t.Fatal(err)
	}
	if got := avail(); got != 6 {
		t.Fatalf("a sync at the consumption millisecond: %d", got)
	}
	// A strictly newer one has seen the goods leave.
	if err := r.store.Commit(ctx, commit(ws, alice, t0+101, nil, grp(jita, trit, 6))); err != nil {
		t.Fatal(err)
	}
	if got := avail(); got != 6 {
		t.Fatalf("after a newer sync that no longer counts them: %d", got)
	}
}

// TestAHoldOnAGroupMissingFromTheLatestSnapshotIsADeficit covers groups that vanished from a sync.
func TestAHoldOnAGroupMissingFromTheLatestSnapshotIsADeficit(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 10), grp(amarr, pye, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(t, svc, ws, "k", g, 4); err != nil {
		t.Fatal(err)
	}
	// The next sync no longer contains the group.
	if err := r.store.Commit(ctx, commit(ws, alice, t0+500, nil, grp(amarr, pye, 1))); err != nil {
		t.Fatal(err)
	}
	av, err := svc.Available(ctx, as(ws), g)
	if err != nil || av.Eligible != 0 || av.Reserved != 4 || av.Deficit != 4 || av.Available != 0 {
		t.Fatalf("%+v %v", av, err)
	}
}

// A hold that was consumed before a newer snapshot which no longer has the type at all leaves no
// shortfall: the goods are gone because they were used, not because they went missing.
func TestAConsumedHoldOnAGroupMissingFromANewerSnapshotLeavesNoShortfall(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	ctx := context.Background()
	clk := clock.NewManual(t0 + 20)
	svc := service(r, clk)
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 100))); err != nil {
		t.Fatal(err)
	}
	res, err := reserve(t, svc, ws, "a", g, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Consume(ctx, as(ws), res.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Commit(ctx, commit(ws, alice, t0+30, nil, grp(jita, pye, 5))); err != nil {
		t.Fatal(err)
	}
	av, err := svc.Available(ctx, as(ws), g)
	if err != nil || av.Eligible != 0 || av.Reserved != 0 || av.Available != 0 || av.Deficit != 0 {
		t.Fatalf("%+v %v", av, err)
	}
}

func TestAReservationOfAnotherWorkspaceIsNotFoundAndIdempotencyIsPerWorkspace(t *testing.T) {
	r := newRig(t)
	a, b := r.workspace(), r.workspace()
	ctx := context.Background()
	svc := service(r, clock.NewManual(t0+1))
	g := inventory.GroupKey{Source: inventory.CharacterSource(alice), LocationID: jita, TypeID: trit}
	for _, ws := range []id.Workspace{a, b} {
		if err := r.store.Commit(ctx, commit(ws, alice, t0, nil, grp(jita, trit, 5))); err != nil {
			t.Fatal(err)
		}
	}
	res, err := reserve(t, svc, a, "same-key", g, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Release(ctx, as(b), res.ID); !errors.Is(err, inventory.ErrNotFound) {
		t.Fatalf("release across workspaces: %v", err)
	}
	if err := svc.Consume(ctx, as(b), res.ID); !errors.Is(err, inventory.ErrNotFound) {
		t.Fatalf("consume across workspaces: %v", err)
	}
	// The same key in the other workspace is a new request against that workspace's own stock.
	if _, err := reserve(t, svc, b, "same-key", g, 5); err != nil {
		t.Fatalf("the other workspace has its own stock and keys: %v", err)
	}
	if err := svc.Release(ctx, as(a), res.ID); err != nil {
		t.Fatal(err)
	}
}

func TestReservationsAreRefusedForAWorkspaceThatIsGone(t *testing.T) {
	r := newRig(t)
	ws := r.workspace()
	if _, err := r.raw.Exec(context.Background(), `DELETE FROM accounts_workspaces WHERE workspace_id = $1`, ws.String()); err != nil {
		t.Fatal(err)
	}
	svc := service(r, clock.NewManual(t0))
	g := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: jita, TypeID: trit}
	var ins *inventory.InsufficientError
	if _, err := reserve(t, svc, ws, "k", g, 1); !errors.As(err, &ins) || ins.Available != 0 {
		t.Fatalf("%v", err)
	}
	if av, err := svc.Available(context.Background(), as(ws), g); err != nil || av.Available != 0 {
		t.Fatalf("%+v %v", av, err)
	}
}
