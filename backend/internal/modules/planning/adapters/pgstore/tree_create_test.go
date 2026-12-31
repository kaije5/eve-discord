package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func goalOf(t *testing.T, ov application.Overview, product id.Type) application.GoalView {
	t.Helper()
	for _, g := range ov.Goals {
		if g.ProductTypeID == product {
			return g
		}
	}
	t.Fatalf("no goal for type %d", product)
	return application.GoalView{}
}

func TestCreateMakesTheGoalsLeavesFirstAndOneTreeRow(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v, err := r.trees.Create(ctx, r.a, spec(true))
	if err != nil {
		t.Fatal(err)
	}
	if v.ID == "" || v.Version != 1 {
		t.Fatalf("a created tree has an id and starts at version 1: %+v", v)
	}
	if n := r.count(`SELECT count(*) FROM planning_trees`); n != 1 {
		t.Fatalf("trees: %d", n)
	}
	if n := r.count(`SELECT count(*) FROM planning_tree_goals WHERE tree_id = $1`, v.ID); n != 2 {
		t.Fatalf("one goal per built node: %d", n)
	}
	// The part a parent builds is created before the parent, so a parent never claims stock its
	// child needs. The two goals share one millisecond: the order is the tree's, not the id's.
	ov, err := r.svc.Overview(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Goals) != 2 || ov.Goals[0].ProductTypeID != component || ov.Goals[1].ProductTypeID != hull {
		t.Fatalf("goal order: %+v", ov.Goals)
	}
	h, c := goalOf(t, ov, hull), goalOf(t, ov, component)
	if h.Units != 2 || c.Units != 2 {
		t.Fatalf("goal units: hull %d, component %d", h.Units, c.Units)
	}
	l := line(t, h, component)
	if l.Policy != domain.Build || l.BuildGoal != c.ID {
		t.Fatalf("the hull line for the component builds it through the component goal: %+v", l)
	}
	if l := line(t, h, mineral); l.Policy != domain.Buy || l.Quantity != 6 {
		t.Fatalf("a part that is bought is a buy line: %+v", l)
	}
	if n := nodeOf(t, v, component); n.GoalID != c.ID {
		t.Fatalf("the node names its goal: %+v", n)
	}
	if n := nodeOf(t, v, mineral); n.GoalID != "" {
		t.Fatalf("a bought part has no goal: %+v", n)
	}
}
