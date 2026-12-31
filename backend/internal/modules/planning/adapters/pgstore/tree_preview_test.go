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

// Found by the L03 acceptance run: a part the pilot could build but has left on buy has no build
// figure, and nothing is wrong with it, so it carries no reason. An empty reason is not one of the
// reasons the wire form allows.
func TestABuildablePartLeftOnBuyHasNoBuildFigureAndNoReason(t *testing.T) {
	r := setupTrees(t)
	v, err := r.trees.Preview(context.Background(), r.a, spec(false))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, n := range v.Nodes {
		if n.Mode != domain.ModeBuy || !n.Buildable {
			continue
		}
		checked++
		if n.Build.State() != domain.Unknown || len(n.Build.Reasons()) != 0 {
			t.Fatalf("part %d is buildable and bought: build figure %v with reasons %q, want unknown with none", n.Type, n.Build.State(), n.Build.Reasons())
		}
	}
	if checked == 0 {
		t.Fatal("the fixture has no buildable part left on buy, so this proves nothing")
	}
}
