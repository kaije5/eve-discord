package pgstore_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// L03 T5: the build policy, its fourth amount and the child goal a build line names (ADR 0046).

// part is the intermediate the parent goal builds.
const part = id.Type(5_000)

// childGoalSpec is a goal whose product is the given part, so a parent can build it.
func childGoalSpec(name string, product id.Type) application.NewGoal {
	c := goal()
	c.Name, c.ProductTypeID, c.Units = name, product, 4
	c.Lines = []application.LineSpec{{TypeID: bought, Quantity: 8, Policy: domain.Buy}}
	return c
}

func childGoal(r *rig) application.GoalView {
	return must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part", part)))
}

// parentOf is a goal that builds part through child and buys one more input.
func parentOf(child string, qty uint64) application.NewGoal {
	g := goal()
	g.Lines = []application.LineSpec{
		{TypeID: part, Quantity: qty, Policy: domain.Build, BuildGoal: child},
		{TypeID: bought, Quantity: 50, Policy: domain.Buy},
	}
	return g
}

func TestABuildLineHasAToBuildAmountAndNeitherAForecastNorAPurchase(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	// A forecast of the very part must not be used: a built part is not a forecast.
	r.col.forecast(part, 1_000, nil)
	parent := must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	g := must(r.svc.Refresh(ctx, r.a, parent.ID))
	l := line(t, g, part)
	if l.Policy != domain.Build || l.BuildGoal != child.ID || l.ToBuild != 4 || l.NeededNow != 0 || l.ExpectedLocally != 0 || l.StillToBuy != 0 {
		t.Fatalf("%+v", l)
	}
	// The ordinary line beside it behaves as before and has nothing to build.
	if b := line(t, g, bought); b.StillToBuy != 50 || b.ToBuild != 0 {
		t.Fatalf("%+v", b)
	}
	// A build line gets no pickup and no shopping suggestion: nothing is left to buy or wait for.
	for _, s := range g.Suggestions {
		if s.TypeID == part {
			t.Fatalf("a suggestion for a built part: %+v", s)
		}
	}
	// Stock of the part at the build location covers part of it; the rest is still to build.
	r.inv.set(part, 1)
	l = line(t, must(r.svc.Refresh(ctx, r.a, parent.ID)), part)
	if l.NeededNow != 1 || l.ToBuild != 3 || l.StillToBuy != 0 {
		t.Fatalf("%+v", l)
	}
	r.inv.set(part, 9)
	l = line(t, must(r.svc.Refresh(ctx, r.a, parent.ID)), part)
	if l.NeededNow != 4 || l.ToBuild != 0 {
		t.Fatalf("%+v", l)
	}
}

func TestEveryLineOfAnUnconsumedGoalAddsUpWithTheFourthAmount(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	r.inv.set(part, 3)
	r.col.forecast(pi, 30, nil)
	g := parentOf(child.ID, 10)
	g.Lines = append(g.Lines, application.LineSpec{TypeID: pi, Quantity: 100, Policy: domain.Wait})
	view := must(r.svc.Refresh(ctx, r.a, must(r.svc.CreateGoal(ctx, r.a, g)).ID))
	for _, l := range view.Lines {
		if l.NeededNow+l.ExpectedLocally+l.StillToBuy+l.ToBuild != l.Quantity {
			t.Errorf("line %d (%s) does not add up: %+v", l.LineNo, l.Policy, l)
		}
	}
}

func TestABuildLineNeedsAnActiveGoalOfItsOwnTypeInTheSameWorkspace(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	otherType := goal()
	otherType.Name, otherType.ProductTypeID = "Other", part+1
	wrongType := must(r.svc.CreateGoal(ctx, r.a, otherType))
	foreign := goal()
	foreign.Name, foreign.ProductTypeID = "Foreign", part
	foreignGoal := must(r.svc.CreateGoal(ctx, r.b, foreign))
	cancelled := must(r.svc.CreateGoal(ctx, r.a, func() application.NewGoal {
		g := foreign
		g.ProductTypeID = part
		g.Lines = []application.LineSpec{{TypeID: pi, Quantity: 1, Policy: domain.Buy}}
		return g
	}()))
	must(r.svc.CancelGoal(ctx, r.a, cancelled.ID, cancelled.Version))

	bad := map[string]application.LineSpec{
		"no child goal":          {TypeID: part, Quantity: 1, Policy: domain.Build},
		"an unknown goal":        {TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: strings.Repeat("0", 32)},
		"a goal of another type": {TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: wrongType.ID},
		"another workspace's":    {TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: foreignGoal.ID},
		"a cancelled goal":       {TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: cancelled.ID},
		"a child on a buy line":  {TypeID: part, Quantity: 1, Policy: domain.Buy, BuildGoal: child.ID},
		"a child on a wait line": {TypeID: part, Quantity: 1, Policy: domain.Wait, BuildGoal: child.ID},
		"a malformed goal id":    {TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: "x'; DROP"},
	}
	for name, spec := range bad {
		t.Run(name, func(t *testing.T) {
			g := goal()
			g.Lines = []application.LineSpec{spec}
			_, err := r.svc.CreateGoal(ctx, r.a, g)
			var invalid application.Invalid
			if !errors.As(err, &invalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_goals WHERE name = 'Test build'`); n != 0 {
		t.Fatalf("%d goals written by refused creates", n)
	}
}

func TestABuildLineCannotClosePartCycleAndEditingKeepsItsChild(t *testing.T) {
	r := setup(t)
	child := childGoal(r) // product part, needs bought
	// A goal for bought that builds part would close part -> bought -> part.
	g := goal()
	g.ProductTypeID = bought
	g.Lines = []application.LineSpec{{TypeID: part, Quantity: 1, Policy: domain.Build, BuildGoal: child.ID}}
	_, err := r.svc.CreateGoal(ctx, r.a, g)
	var invalid application.Invalid
	if !errors.As(err, &invalid) || !strings.Contains(string(invalid), "itself") {
		t.Fatalf("got %v", err)
	}
}

func TestEditingABuildLineRaisesItsRevisionOnlyWhenTheChildOrQuantityChanges(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	second := goal()
	second.Name, second.ProductTypeID = "Second part", part
	second.Lines = []application.LineSpec{{TypeID: pi, Quantity: 1, Policy: domain.Buy}}
	other := must(r.svc.CreateGoal(ctx, r.a, second))
	parent := must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	edit := func(g application.GoalView, specs ...application.LineSpec) application.GoalView {
		return must(r.svc.EditGoal(ctx, r.a, g.ID, g.Version, application.GoalEdit{Name: g.Name, Units: g.Units, Lines: specs}))
	}
	buy := application.LineSpec{TypeID: bought, Quantity: 50, Policy: domain.Buy}
	same := edit(parent, application.LineSpec{TypeID: part, Quantity: 4, Policy: domain.Build, BuildGoal: child.ID}, buy)
	if l := line(t, same, part); l.Revision != 1 || l.BuildGoal != child.ID {
		t.Fatalf("an unchanged build line moved: %+v", l)
	}
	moved := edit(same, application.LineSpec{TypeID: part, Quantity: 4, Policy: domain.Build, BuildGoal: other.ID}, buy)
	if l := line(t, moved, part); l.Revision != 2 || l.BuildGoal != other.ID {
		t.Fatalf("a changed child: %+v", l)
	}
	// Flipping to buy drops the child; flipping back needs one again.
	flipped := edit(moved, application.LineSpec{TypeID: part, Quantity: 4, Policy: domain.Buy}, buy)
	if l := line(t, flipped, part); l.Revision != 3 || l.BuildGoal != "" || l.StillToBuy != 4 {
		t.Fatalf("flip to buy: %+v", l)
	}
	if r.count(`SELECT COUNT(*) FROM planning_lines WHERE goal_id = $1 AND type_id = $2 AND build_goal IS NOT NULL`, parent.ID, int64(part)) != 0 {
		t.Fatal("a buy line still names a child goal")
	}
	_, err := r.svc.EditGoal(ctx, r.a, flipped.ID, flipped.Version, application.GoalEdit{Name: "x", Units: 1,
		Lines: []application.LineSpec{{TypeID: part, Quantity: 4, Policy: domain.Build}, buy}})
	var invalid application.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("a build line without a child: %v", err)
	}
}

func TestAReplanCannotMakeALineBuildAndAReplanOfABuildLineDropsItsChild(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	parent := must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	plain := must(r.svc.CreateGoal(ctx, r.a, func() application.NewGoal {
		g := goal()
		g.ProductTypeID = product + 1
		return g
	}()))
	_, err := r.svc.Replan(ctx, r.a, plain.ID, plain.Version, 1, domain.Build)
	var invalid application.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("replan to build: %v", err)
	}
	g := must(r.svc.Replan(ctx, r.a, parent.ID, parent.Version, 1, domain.Buy))
	if l := line(t, g, part); l.Policy != domain.Buy || l.BuildGoal != "" || l.Revision != 2 {
		t.Fatalf("%+v", l)
	}
	if r.count(`SELECT COUNT(*) FROM planning_lines WHERE goal_id = $1 AND build_goal IS NOT NULL`, parent.ID) != 0 {
		t.Fatal("the replanned line still names its child goal")
	}
}

func TestTheDatabaseKeepsBuildAndItsChildTogether(t *testing.T) {
	r := setup(t)
	child := childGoal(r)
	parent := must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	for name, sql := range map[string]string{
		"build without a child": `UPDATE planning_lines SET build_goal = NULL WHERE goal_id = $1 AND type_id = 5000`,
		"a child without build": `UPDATE planning_lines SET build_goal = $2 WHERE goal_id = $1 AND type_id = 34`,
		"an unknown policy":     `UPDATE planning_lines SET policy = 'sell' WHERE goal_id = $1 AND type_id = 34`,
		"an unknown goal":       `UPDATE planning_lines SET build_goal = 'ffffffffffffffffffffffffffffffff' WHERE goal_id = $1 AND type_id = 5000`,
	} {
		t.Run(name, func(t *testing.T) {
			args := []any{parent.ID}
			if strings.Contains(sql, "$2") {
				args = append(args, child.ID)
			}
			if _, err := r.conn.Exec(ctx, sql, args...); err == nil {
				t.Fatal("the database accepted it")
			}
		})
	}
}
