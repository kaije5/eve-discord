package pgstore_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func TestTwoChangesFromOneVersionLetOnlyTheFirstWin(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := rootOnly(t, r)
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild); err != nil {
		t.Fatal(err)
	}
	// The second change was computed from the same version: it is a conflict and writes nothing.
	before := planningRows(r.rig)
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild); !isErr(err, application.ErrConflict) {
		t.Fatalf("a flip from an old version: %v", err)
	}
	if _, err := r.trees.Cancel(ctx, r.a, v.ID, v.Version); !isErr(err, application.ErrConflict) {
		t.Fatalf("a cancel from an old version: %v", err)
	}
	if planningRows(r.rig) != before {
		t.Fatal("a conflict wrote rows")
	}
}

// A goal edited meanwhile makes the tree change a conflict, and the goals it would have created
// are not left behind.
func TestAGoalEditedMeanwhileMakesTheTreeChangeAConflictAndKeepsNothing(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	rootOnly(t, r)
	h := goalOf(t, must(r.svc.Overview(ctx, r.a)), hull)
	row := must(r.store.Trees(ctx, r.a.Workspace()))[0]
	// The pilot edits the hull goal after the tree change was computed from version h.Version.
	if _, err := r.svc.EditGoal(ctx, r.a, h.ID, h.Version, application.GoalEdit{Name: "Renamed", Units: h.Units, Lines: specsOf(h)}); err != nil {
		t.Fatal(err)
	}
	after := planningRows(r.rig)
	err := r.store.ApplyTree(ctx, r.a.Workspace(), application.TreeWrite{Tree: row.ID, Version: row.Version,
		Inserts: []application.TreeGoalInsert{{Node: component, Depth: 1, Goal: application.NewGoalRow{ID: fmt.Sprintf("%032x", 77), Name: "Build 5100",
			Product: component, Units: 2, Source: source(), LocationID: home, Lines: []application.LineSpec{{TypeID: mineral, Quantity: 10, Policy: domain.Buy}}}}},
		Edits: []application.GoalEditWrite{{Goal: h.ID, Version: h.Version, Name: "Build 5000", Units: h.Units, Lines: specsOf(h)}}}, r.clk.Now())
	if !isErr(err, application.ErrConflict) {
		t.Fatalf("a stale goal version: %v", err)
	}
	if planningRows(r.rig) != after {
		t.Fatal("the new goal was left behind by the rolled back change")
	}
}

func specsOf(g application.GoalView) []application.LineSpec {
	var out []application.LineSpec
	for _, l := range g.Lines {
		out = append(out, application.LineSpec{TypeID: l.TypeID, Quantity: l.Quantity, Policy: l.Policy, BuildGoal: l.BuildGoal})
	}
	return out
}

func TestTheLimitsOfTreesAndGoalsAreEnforcedByTheStore(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	for i := 0; i < application.MaxActiveTrees; i++ {
		if _, err := r.trees.Create(ctx, r.a, spec(false)); err != nil {
			t.Fatalf("tree %d: %v", i, err)
		}
	}
	before := planningRows(r.rig)
	if _, err := r.trees.Create(ctx, r.a, spec(false)); !isInvalid(err) {
		t.Fatalf("an eleventh active tree: %v", err)
	}
	if planningRows(r.rig) != before {
		t.Fatal("a refused tree wrote rows")
	}
	// Another workspace has its own ten.
	if _, err := r.trees.Create(ctx, r.b, spec(false)); err != nil {
		t.Fatalf("another workspace: %v", err)
	}
}

func TestATreeThatWouldPassTheActiveGoalCapIsRefusedWhole(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	var inserts []application.TreeGoalInsert
	for i := 0; i < application.MaxActiveGoals+1; i++ {
		inserts = append(inserts, application.TreeGoalInsert{Node: id.Type(70_000 + i), Goal: application.NewGoalRow{ID: fmt.Sprintf("%032x", 1_000+i),
			Name: "x", Product: id.Type(70_000 + i), Units: 1, Source: source(), LocationID: home,
			Lines: []application.LineSpec{{TypeID: mineral, Quantity: 1, Policy: domain.Buy}}}})
	}
	err := r.store.ApplyTree(ctx, r.a.Workspace(), application.TreeWrite{Create: &application.NewTreeRow{ID: fmt.Sprintf("%032x", 5), Root: hull, Units: 1,
		Source: source(), LocationID: home}, Inserts: inserts}, r.clk.Now())
	if !isInvalid(err) {
		t.Fatalf("over the goal cap: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM planning_goals`) + r.count(`SELECT count(*) FROM planning_trees`); n != 0 {
		t.Fatalf("a refused tree left %d rows", n)
	}
}
