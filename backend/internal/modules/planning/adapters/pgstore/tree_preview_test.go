package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func TestPreviewShowsTheExpandedTreeAndWritesNothing(t *testing.T) {
	r := setupTrees(t)
	before := planningRows(r.rig)

	v, err := r.trees.Preview(context.Background(), r.a, spec(true))
	if err != nil {
		t.Fatal(err)
	}
	// Two hulls need 2 components; the mineral and the shared part are used by both parents.
	if n := nodeOf(t, v, hull); n.Mode != domain.ModeBuild || n.Quantity != 2 || n.Runs != 2 {
		t.Fatalf("hull node: %+v", n)
	}
	if n := nodeOf(t, v, component); n.Mode != domain.ModeBuild || n.Quantity != 2 {
		t.Fatalf("component node: %+v", n)
	}
	if n := nodeOf(t, v, mineral); n.Quantity != 2*3+2*5 || n.Mode != domain.ModeBuy {
		t.Fatalf("mineral demand must be summed over both parents: %+v", n)
	}
	if n := nodeOf(t, v, shared); n.Quantity != 2*2+2*4 {
		t.Fatalf("shared demand: %+v", n)
	}
	if n := nodeOf(t, v, rareBit); n.Reason != domain.ReasonNoRecipe || n.Buildable {
		t.Fatalf("a part with no recipe is a purchase leaf: %+v", n)
	}
	if v.ID != "" {
		t.Fatalf("a preview has no tree id: %q", v.ID)
	}
	if after := planningRows(r.rig); after != before {
		t.Fatalf("preview wrote %d rows", after-before)
	}
	if r.hubs.holds != 0 || len(r.hubs.held) != 0 {
		t.Fatalf("preview registered market demand: %+v", r.hubs.held)
	}
}
