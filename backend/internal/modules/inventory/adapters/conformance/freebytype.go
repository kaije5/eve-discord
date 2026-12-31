package conformance

import (
	"context"
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
)

// RunFreeByType checks the free-stock listing the build planner reads (L03 T4) against a store:
// groups across locations and sources, net of every active reservation and of the floor, never
// another workspace's stock.
func RunFreeByType(t *testing.T, env Env) {
	t.Helper()
	const (
		tritanium = id.Type(34)
		pyerite   = id.Type(35)
		mexallon  = id.Type(36)
		isogen    = id.Type(37)
		at        = clock.Millis(1_000)
	)
	ctx := context.Background()
	char := inventory.CharacterSource(id.NewCharacter(90))
	other := inventory.CharacterSource(id.NewCharacter(91))
	grp := func(s inventory.Source, loc uint64, ty id.Type) inventory.GroupKey {
		return inventory.GroupKey{Source: s, LocationID: loc, TypeID: ty}
	}
	setup := func(t *testing.T) (*application.Service, Backend, actor.Actor, actor.Actor) {
		wsA, wsB := newWorkspace(t), newWorkspace(t)
		be := env.New(t, wsA, wsB)
		svc := application.New(be.Store(), clock.NewManual(at), id.NewSequence("free-by-type-"+wsA.String()), application.Options{ReservationsEnabled: true})
		return svc, be, authority.Mint(wsA), authority.Mint(wsB)
	}
	observe := func(t *testing.T, be Backend, a actor.Actor, g inventory.GroupKey, eligible uint64) {
		t.Helper()
		if err := be.Observe(a.Workspace(), g, eligible, at); err != nil {
			t.Fatal(err)
		}
	}
	free := func(t *testing.T, svc *application.Service, a actor.Actor, types ...id.Type) map[id.Type][]application.FreeGroup {
		t.Helper()
		got, err := svc.FreeByType(ctx, a, types)
		if err != nil {
			t.Fatalf("FreeByType: %v", err)
		}
		return got
	}

	t.Run("groups across locations and sources are listed in key order", func(t *testing.T) {
		svc, be, a, _ := setup(t)
		observe(t, be, a, grp(char, 60003760, tritanium), 100)
		observe(t, be, a, grp(char, 60008494, tritanium), 40)
		observe(t, be, a, grp(other, 60003760, tritanium), 7)
		observe(t, be, a, grp(inventory.ManualSource(), 5, tritanium), 3)
		observe(t, be, a, grp(char, 60003760, pyerite), 9)
		got := free(t, svc, a, tritanium, pyerite)
		want := map[id.Type][]application.FreeGroup{
			tritanium: {
				{Key: grp(char, 60003760, tritanium), Free: 100},
				{Key: grp(char, 60008494, tritanium), Free: 40},
				{Key: grp(other, 60003760, tritanium), Free: 7},
				{Key: grp(inventory.ManualSource(), 5, tritanium), Free: 3},
			},
			pyerite: {{Key: grp(char, 60003760, pyerite), Free: 9}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v\nwant %+v", got, want)
		}
	})

	t.Run("reserved units never appear free", func(t *testing.T) {
		svc, be, a, _ := setup(t)
		g1, g2 := grp(char, 60003760, tritanium), grp(char, 60008494, tritanium)
		observe(t, be, a, g1, 100)
		observe(t, be, a, g2, 40)
		for i, r := range []inventory.ReserveRequest{
			{IdempotencyKey: "plan-1", OwnerRef: "industry:plan-1", Group: g1, Quantity: 70},
			{IdempotencyKey: "trip-1", OwnerRef: "logistics:trip-1", Group: g2, Quantity: 40},
		} {
			if _, err := svc.Reserve(ctx, a, r); err != nil {
				t.Fatalf("reserve %d: %v", i, err)
			}
		}
		got := free(t, svc, a, tritanium)
		want := map[id.Type][]application.FreeGroup{tritanium: {{Key: g1, Free: 30}}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v want %+v (a fully reserved group must not be listed)", got, want)
		}
	})

	t.Run("a released reservation frees its units again", func(t *testing.T) {
		svc, be, a, _ := setup(t)
		g := grp(char, 60003760, tritanium)
		observe(t, be, a, g, 50)
		r, err := svc.Reserve(ctx, a, inventory.ReserveRequest{IdempotencyKey: "k", OwnerRef: "o", Group: g, Quantity: 50})
		if err != nil {
			t.Fatal(err)
		}
		if got := free(t, svc, a, tritanium); len(got) != 0 {
			t.Fatalf("fully held stock listed: %+v", got)
		}
		if err := svc.Release(ctx, a, r.ID); err != nil {
			t.Fatal(err)
		}
		if got := free(t, svc, a, tritanium)[tritanium]; !reflect.DeepEqual(got, []application.FreeGroup{{Key: g, Free: 50}}) {
			t.Fatalf("after release: %+v", got)
		}
	})

	t.Run("the floor is not offered as free and agrees with Available", func(t *testing.T) {
		svc, be, a, _ := setup(t)
		g1, g2 := grp(char, 1, mexallon), grp(char, 2, mexallon)
		observe(t, be, a, g1, 30)
		observe(t, be, a, g2, 10)
		if err := be.SetFloor(a.Workspace(), mexallon, 35); err != nil {
			t.Fatal(err)
		}
		got := free(t, svc, a, mexallon)[mexallon]
		for _, f := range got {
			av, err := svc.Available(ctx, a, f.Key)
			if err != nil {
				t.Fatal(err)
			}
			if av.Available != f.Free {
				t.Fatalf("%v: listed %d, Available says %d", f.Key, f.Free, av.Available)
			}
		}
		var total uint64
		for _, f := range got {
			total += f.Free
		}
		if total != 5 {
			t.Fatalf("free after a floor of 35 out of 40 = %d, want 5 (%+v)", total, got)
		}
	})

	t.Run("another workspace sees nothing", func(t *testing.T) {
		svc, be, a, b := setup(t)
		g := grp(char, 60003760, tritanium)
		observe(t, be, a, g, 100)
		observe(t, be, a, grp(inventory.ManualSource(), 5, pyerite), 8)
		if got := free(t, svc, a, tritanium, pyerite); len(got) != 2 {
			t.Fatalf("owner must see both types: %+v", got)
		}
		if got := free(t, svc, b, tritanium, pyerite); len(got) != 0 {
			t.Fatalf("workspace B saw workspace A's stock: %+v", got)
		}
		if _, err := svc.Reserve(ctx, a, inventory.ReserveRequest{IdempotencyKey: "k", OwnerRef: "o", Group: g, Quantity: 60}); err != nil {
			t.Fatal(err)
		}
		if got := free(t, svc, b, tritanium); len(got) != 0 {
			t.Fatalf("workspace B saw stock after A reserved: %+v", got)
		}
		if got := free(t, svc, a, tritanium)[tritanium]; !reflect.DeepEqual(got, []application.FreeGroup{{Key: g, Free: 40}}) {
			t.Fatalf("A's reservation must not change B and must show for A: %+v", got)
		}
	})

	t.Run("unknown types, repeats and an empty request", func(t *testing.T) {
		svc, be, a, _ := setup(t)
		observe(t, be, a, grp(char, 1, isogen), 4)
		got := free(t, svc, a, isogen, isogen, tritanium)
		if want := map[id.Type][]application.FreeGroup{isogen: {{Key: grp(char, 1, isogen), Free: 4}}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v want %+v", got, want)
		}
		if got := free(t, svc, a); len(got) != 0 {
			t.Fatalf("no types asked, got %+v", got)
		}
	})
}
