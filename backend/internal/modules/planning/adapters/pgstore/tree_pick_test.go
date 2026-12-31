package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

func TestAPickOverridePersistsAndDropsWhenItsEvidenceChanges(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	r.inv.set(mineral, 30)
	r.groups.set(mineral, groupAt(home, mineral, 30), groupAt(elsewhere, mineral, 50))
	created := must(r.trees.Create(ctx, r.a, spec(true)))

	// The pilot picks the stack elsewhere, which had 50 free units.
	v, err := r.trees.SetPick(ctx, r.a, created.ID, created.Version, mineral, groupAt(elsewhere, mineral, 0).Key)
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != created.Version+1 {
		t.Fatalf("a pick is a change of the tree: version %d", v.Version)
	}
	picks := nodeOf(t, v, mineral).Stock.Picks
	if len(picks) != 1 || picks[0].Key.LocationID != elsewhere || picks[0].Units != 16 || picks[0].Counts || !picks[0].Override {
		t.Fatalf("the override replaces the automatic pick and is advice: %+v", picks)
	}
	// It survives a refresh while the group still has what it had.
	again := must(r.trees.Get(ctx, r.a, created.ID))
	if p := nodeOf(t, again, mineral).Stock.Picks; len(p) != 1 || p[0].Key.LocationID != elsewhere {
		t.Fatalf("the override must survive a refresh: %+v", p)
	}
	// More units never change the evidence against it.
	r.groups.set(mineral, groupAt(home, mineral, 30), groupAt(elsewhere, mineral, 80))
	if p := nodeOf(t, must(r.trees.Get(ctx, r.a, created.ID)), mineral).Stock.Picks; len(p) != 1 || p[0].Key.LocationID != elsewhere {
		t.Fatalf("a group with more free units keeps the override: %+v", p)
	}
	// Its group now has fewer free units than when the pick was made: the pick is dropped.
	r.groups.set(mineral, groupAt(home, mineral, 30), groupAt(elsewhere, mineral, 49))
	dropped := must(r.trees.Get(ctx, r.a, created.ID))
	if p := nodeOf(t, dropped, mineral).Stock.Picks; len(p) != 1 || p[0].Key.LocationID != home || p[0].Override {
		t.Fatalf("a pick whose evidence fell is dropped and the automatic pick returns: %+v", p)
	}
	if n := r.count(`SELECT count(*) FROM planning_tree_picks`); n != 0 {
		t.Fatalf("the dropped pick is gone from storage: %d", n)
	}
}

func TestAPickNeedsTheCurrentVersionARealGroupAndYourOwnTree(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	r.groups.set(mineral, groupAt(home, mineral, 30))
	created := must(r.trees.Create(ctx, r.a, spec(true)))
	key := groupAt(home, mineral, 0).Key

	if _, err := r.trees.SetPick(ctx, r.a, created.ID, created.Version+5, mineral, key); !isErr(err, application.ErrConflict) {
		t.Fatalf("a stale version: %v", err)
	}
	if _, err := r.trees.SetPick(ctx, r.a, created.ID, created.Version, mineral, groupAt(elsewhere, mineral, 0).Key); !isInvalid(err) {
		t.Fatalf("a group with no free units: %v", err)
	}
	if _, err := r.trees.SetPick(ctx, r.a, created.ID, created.Version, rareBit, groupAt(home, rareBit, 0).Key); !isInvalid(err) {
		t.Fatalf("a group of another type: %v", err)
	}
	if _, err := r.trees.SetPick(ctx, r.b, created.ID, created.Version, mineral, key); !isErr(err, application.ErrNotFound) {
		t.Fatalf("another workspace's tree: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM planning_tree_picks`); n != 0 {
		t.Fatalf("a refused pick writes nothing: %d", n)
	}
	// Clearing the override is the pilot's act too.
	v := must(r.trees.SetPick(ctx, r.a, created.ID, created.Version, mineral, key))
	v = must(r.trees.ClearPick(ctx, r.a, created.ID, v.Version, mineral))
	if p := nodeOf(t, v, mineral).Stock.Picks; len(p) != 1 || p[0].Override {
		t.Fatalf("cleared: %+v", p)
	}
}
