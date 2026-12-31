package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// A neighbour that cannot answer fails the read. The planner shows no tree built on a guess: not
// one with no stock, no recipes or no forecast in place of the answer it did not get.
func TestAPortFailureFailsTheRefreshAndShowsNoGuess(t *testing.T) {
	cases := []struct {
		name string
		down func(r *treeRig)
	}{
		{"recipes", func(r *treeRig) { r.rec.down = errDown }},
		{"free stock", func(r *treeRig) { r.groups.down = errDown }},
		{"forecasts", func(r *treeRig) { r.col.down = errDown }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := setupTrees(t)
			ctx := context.Background()
			created := must(r.trees.Create(ctx, r.a, spec(true)))
			c.down(r)

			v, err := r.trees.Get(ctx, r.a, created.ID)
			if !isErr(err, application.ErrUnavailable) {
				t.Fatalf("want ErrUnavailable, got %v", err)
			}
			if len(v.Nodes) != 0 || v.ID != "" {
				t.Fatalf("a failed refresh shows nothing: %+v", v)
			}
			if _, err := r.trees.Preview(ctx, r.a, spec(true)); c.name != "forecasts" && !isErr(err, application.ErrUnavailable) {
				t.Fatalf("preview: want ErrUnavailable, got %v", err)
			}
		})
	}
}

func TestACreateThatCannotReadItsInputsWritesNothing(t *testing.T) {
	r := setupTrees(t)
	r.rec.down = errDown
	before := planningRows(r.rig)
	if _, err := r.trees.Create(context.Background(), r.a, spec(true)); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if planningRows(r.rig) != before {
		t.Fatal("a refused create wrote rows")
	}
}

func TestATreeOverALimitOrWithNothingToBuildIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	before := planningRows(r.rig)
	// A recipe loop: the component needs the hull.
	loop := chain()
	rc := loop[component][0]
	rc.Materials = append(append([]domainMaterial(nil), rc.Materials...), domainMaterial{TypeID: hull, Base: 1})
	loop[component] = []domainRecipe{rc}
	r.rec.by = loop
	if _, err := r.trees.Create(ctx, r.a, spec(true)); !isErr(err, domainErrTreeCycle) {
		t.Fatalf("a recipe loop must be named: %v", err)
	}
	// Nothing owned: a tree with no goal to make.
	r.rec.by = map[id.Type][]domainRecipe{hull: {{Blueprint: 9_000, ProductPerRun: 1, Materials: []domainMaterial{{TypeID: mineral, Base: 1}}}}}
	if _, err := r.trees.Create(ctx, r.a, spec(true)); !isInvalid(err) {
		t.Fatalf("no owned blueprint: %v", err)
	}
	if planningRows(r.rig) != before {
		t.Fatal("a refused create wrote rows")
	}
}
