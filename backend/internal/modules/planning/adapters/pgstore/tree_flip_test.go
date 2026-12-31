package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// rootOnly is a tree whose root is built and every part is bought.
func rootOnly(t *testing.T, r *treeRig) application.TreeView {
	t.Helper()
	return must(r.trees.Create(context.Background(), r.a, spec(false)))
}

func openShopping(t *testing.T, g application.GoalView, typ int) application.SuggestionView {
	t.Helper()
	for _, s := range g.Suggestions {
		if int(s.TypeID) == typ && s.Kind == application.Shopping && s.Status == application.Open {
			return s
		}
	}
	t.Fatalf("no open shopping suggestion of type %d in %+v", typ, g.Suggestions)
	return application.SuggestionView{}
}

func TestFlippingToBuildWithNothingCommittedSupersedesTheOpenPurchase(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := rootOnly(t, r)
	if n := r.count(`SELECT count(*) FROM planning_tree_goals`); n != 1 {
		t.Fatalf("a tree of only the root has one goal: %d", n)
	}
	h := goalOf(t, must(r.svc.Overview(ctx, r.a)), hull)
	old := openShopping(t, h, int(component))

	v, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != 2 {
		t.Fatalf("a flip is a change of the tree: %d", v.Version)
	}
	c := nodeOf(t, v, component)
	if c.Mode != domain.ModeBuild || c.GoalID == "" {
		t.Fatalf("the part is now built by a goal of its own: %+v", c)
	}
	ov := must(r.svc.Overview(ctx, r.a))
	h = goalOf(t, ov, hull)
	l := line(t, h, component)
	if l.Policy != domain.Build || l.BuildGoal != c.GoalID || l.Revision != 2 || l.ToBuild != 2 {
		t.Fatalf("the parent line builds the part under a new revision: %+v", l)
	}
	if got := suggestion(h, old.ID); got.Status != application.Superseded {
		t.Fatalf("the open purchase of the old revision is superseded: %+v", got)
	}
	// The child goal was created before the edit and carries the part's own inputs.
	child := goalOf(t, ov, component)
	if l := line(t, child, mineral); l.Quantity != 10 || l.Policy != domain.Buy {
		t.Fatalf("child inputs: %+v", l)
	}
	if len(h.Exceptions) != 0 {
		t.Fatalf("nothing was committed, so nothing is outdated: %+v", h.Exceptions)
	}
}

func TestFlippingToBuildAfterCommittingToBuyLeavesTheCommitmentAndFlagsIt(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := rootOnly(t, r)
	h := goalOf(t, must(r.svc.Overview(ctx, r.a)), hull)
	old := openShopping(t, h, int(component))
	must(r.svc.Commit(ctx, r.a, old.ID))
	// One of the two parts was delivered on the trip the pilot put it on.
	r.trips.set("trip-1", old.RequirementRef, component, 2, 1)

	v, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild)
	if err != nil {
		t.Fatal(err)
	}
	h = goalOf(t, must(r.svc.Overview(ctx, r.a)), hull)
	if got := suggestion(h, old.ID); got.Status != application.Committed {
		t.Fatalf("a flip never touches what the pilot committed: %+v", got)
	}
	var flagged bool
	for _, e := range h.Exceptions {
		flagged = flagged || (e.Kind == application.CommittedOutdated && e.LineNo == line(t, h, component).LineNo)
	}
	if !flagged {
		t.Fatalf("the goal reports the commitment as outdated: %+v", h.Exceptions)
	}
	if l := line(t, h, component); l.Received != 1 || l.NeededNow != 1 || l.ToBuild != 1 {
		t.Fatalf("goods that arrive still count, so nothing is bought and built twice: %+v", l)
	}
	if n := nodeOf(t, v, component); n.Position == nil || n.Position.ToBuild != 1 {
		t.Fatalf("the node shows it: %+v", n.Position)
	}
}

func TestFlippingToBuyCancelsTheChildGoalButNeverItsCommittedSuggestions(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	ov := must(r.svc.Overview(ctx, r.a))
	child := goalOf(t, ov, component)
	kept := openShopping(t, child, int(mineral))
	must(r.svc.Commit(ctx, r.a, kept.ID))
	// A plan that only holds its inputs does not stop the flip.
	r.plans.by["plan-1"] = industry.PlanView{ID: "plan-1", ProductType: component, Status: industry.Reserved}
	must(r.svc.LinkPlan(ctx, r.a, child.ID, child.Version, "plan-1"))
	v = must(r.trees.Get(ctx, r.a, v.ID))

	v, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuy)
	if err != nil {
		t.Fatal(err)
	}
	ov = must(r.svc.Overview(ctx, r.a))
	child = goalOf(t, ov, component)
	if child.State != application.GoalCancelled {
		t.Fatalf("the child goal is cancelled: %+v", child.State)
	}
	if got := suggestion(child, kept.ID); got.Status != application.Committed {
		t.Fatalf("its committed suggestion stays: %+v", got)
	}
	h := goalOf(t, ov, hull)
	if l := line(t, h, component); l.Policy != domain.Buy || l.BuildGoal != "" || l.Revision != 2 || l.StillToBuy != 2 {
		t.Fatalf("the parent line buys again under a new revision: %+v", l)
	}
	openShopping(t, h, int(component))
	if n := nodeOf(t, v, component); n.Mode != domain.ModeBuy || n.GoalID != "" {
		t.Fatalf("node: %+v", n)
	}
	if n := r.count(`SELECT count(*) FROM planning_tree_goals`); n != 1 {
		t.Fatalf("the cancelled goal leaves the tree: %d", n)
	}
}

func TestFlippingToBuyIsRefusedWhileTheChildPlanIsRunningAndWritesNothing(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	child := goalOf(t, must(r.svc.Overview(ctx, r.a)), component)
	r.plans.by["plan-1"] = industry.PlanView{ID: "plan-1", ProductType: component, Status: industry.Running}
	must(r.svc.LinkPlan(ctx, r.a, child.ID, child.Version, "plan-1"))
	before := planningRows(r.rig)
	v = must(r.trees.Get(ctx, r.a, v.ID))

	_, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuy)
	if !isErr(err, application.ErrPlanStarted) {
		t.Fatalf("want ErrPlanStarted, got %v", err)
	}
	if planningRows(r.rig) != before {
		t.Fatal("a refused flip wrote rows")
	}
	if got := goalOf(t, must(r.svc.Overview(ctx, r.a)), component); got.State != application.GoalActive {
		t.Fatalf("planning never cancels a running plan's goal: %v", got.State)
	}
}

func TestAFlipNeedsAnOwnedBlueprintTheCurrentVersionAndNeverMovesTheRoot(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := rootOnly(t, r)
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, rareBit, domain.ModeBuild); !isInvalid(err) {
		t.Fatalf("a part with no recipe cannot be built: %v", err)
	}
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, hull, domain.ModeBuy); !isInvalid(err) {
		t.Fatalf("the root stays built: %v", err)
	}
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version+3, component, domain.ModeBuild); !isErr(err, application.ErrConflict) {
		t.Fatalf("a stale version: %v", err)
	}
	if _, err := r.trees.Flip(ctx, r.b, v.ID, v.Version, component, domain.ModeBuild); !isErr(err, application.ErrNotFound) {
		t.Fatalf("another workspace's tree: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM planning_tree_goals`); n != 1 {
		t.Fatalf("refused flips write nothing: %d", n)
	}
}

// Building a part used by two parents changes the quantity its other parent asks for. The goals of
// the tree follow the flip, not only the one line that changed.
func TestAFlipKeepsEveryGoalOfTheTreeInStepWithTheNewDemand(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := rootOnly(t, r)
	h := goalOf(t, must(r.svc.Overview(ctx, r.a)), hull)
	if l := line(t, h, shared); l.Quantity != 4 {
		t.Fatalf("setup: %+v", l)
	}
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild); err != nil {
		t.Fatal(err)
	}
	ov := must(r.svc.Overview(ctx, r.a))
	if l := line(t, goalOf(t, ov, hull), shared); l.Quantity != 4 || l.Revision != 1 {
		t.Fatalf("an input whose quantity did not change keeps its revision: %+v", l)
	}
	if l := line(t, goalOf(t, ov, component), shared); l.Quantity != 8 {
		t.Fatalf("the child asks for its own share: %+v", l)
	}
}
