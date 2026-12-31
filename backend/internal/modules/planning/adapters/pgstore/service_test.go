package pgstore_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

var ctx = context.Background()

func TestOnePickupAndOneShoppingRequirementAndReplaysAddNothing(t *testing.T) {
	r, g := started(t)
	p, b := line(t, g, pi), line(t, g, bought)
	if p.NeededNow != 0 || p.ExpectedLocally != 100 || p.StillToBuy != 0 {
		t.Fatalf("pi line: %+v", p)
	}
	if b.NeededNow != 0 || b.ExpectedLocally != 0 || b.StillToBuy != 50 {
		t.Fatalf("bought line: %+v", b)
	}
	if len(g.Suggestions) != 2 {
		t.Fatalf("suggestions: %+v", g.Suggestions)
	}
	pickup, shop := open(t, g, application.Pickup), open(t, g, application.Shopping)
	if pickup.TypeID != pi || pickup.Quantity != 100 || shop.TypeID != bought || shop.Quantity != 50 {
		t.Fatalf("pickup %+v shop %+v", pickup, shop)
	}
	if pickup.DueAt == nil || int64(*pickup.DueAt) != int64(start)+2*day {
		t.Fatalf("due %v", pickup.DueAt)
	}
	if !strings.HasPrefix(shop.RequirementRef, "planning:"+g.ID+":") {
		t.Fatalf("reference %q", shop.RequirementRef)
	}
	for i := 0; i < 5; i++ {
		again := must(r.svc.Refresh(ctx, r.a, g.ID))
		if !reflect.DeepEqual(again.Suggestions, g.Suggestions) {
			t.Fatalf("replay %d changed the suggestions: %+v", i, again.Suggestions)
		}
	}
	ov := must(r.svc.Overview(ctx, r.a))
	if len(ov.Goals) != 1 || len(ov.Goals[0].Suggestions) != 2 || !ov.SuggestionsEnabled {
		t.Fatalf("overview: %+v", ov)
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_suggestions WHERE workspace_id = $1`, wsA); n != 2 {
		t.Fatalf("%d suggestion rows after replays", n)
	}
}

func TestAForecastIsNeverCountedAsOwned(t *testing.T) {
	_, g := started(t)
	p := line(t, g, pi)
	if p.NeededNow != 0 || p.Received != 0 || p.ExpectedLocally != 100 {
		t.Fatalf("%+v", p)
	}
}

func TestAMissedPickupIsFlaggedAndOnlyAnExplicitReplanMovesOn(t *testing.T) {
	r, g := started(t)
	pickupID, shopID := open(t, g, application.Pickup).ID, open(t, g, application.Shopping).ID
	must(r.svc.Commit(ctx, r.a, pickupID))
	must(r.svc.Commit(ctx, r.a, shopID))

	// The forecast ends, nothing was collected, and the colony no longer forecasts anything.
	r.clk.Advance(3 * 24 * time.Hour)
	r.col.clearForecast()
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if n := len(ofKind(g, application.Pickup, application.Missed)); n != 1 {
		t.Fatalf("%d missed pickups: %+v", n, g.Suggestions)
	}
	var sawMissed bool
	for _, e := range g.Exceptions {
		sawMissed = sawMissed || e.Kind == application.MissedPickup
	}
	if !sawMissed || !line(t, g, pi).Blocked || line(t, g, pi).StillToBuy != 100 {
		t.Fatalf("exceptions %+v line %+v", g.Exceptions, line(t, g, pi))
	}
	// The planner does not repair it by itself: no new suggestion, nothing committed changed.
	if len(ofKind(g, application.Shopping, application.Open)) != 0 || len(ofKind(g, application.Shopping, application.Committed)) != 1 {
		t.Fatalf("suggestions: %+v", g.Suggestions)
	}
	for i := 0; i < 3; i++ {
		again := must(r.svc.Refresh(ctx, r.a, g.ID))
		if !reflect.DeepEqual(again.Suggestions, g.Suggestions) {
			t.Fatalf("a replay changed the suggestions: %+v", again.Suggestions)
		}
	}

	g = must(r.svc.Replan(ctx, r.a, g.ID, g.Version, line(t, g, pi).LineNo, domain.Buy))
	if n := len(ofKind(g, application.Pickup, application.Replanned)); n != 1 {
		t.Fatalf("%d replanned: %+v", n, g.Suggestions)
	}
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if line(t, g, pi).Blocked {
		t.Fatal("the line is still blocked after the replan")
	}
	var shop application.SuggestionView
	for _, s := range g.Suggestions {
		if s.TypeID == pi && s.Kind == application.Shopping {
			shop = s
		}
	}
	if shop.Status != application.Open || shop.Quantity != 100 || shop.LineRevision != 2 {
		t.Fatalf("new shopping suggestion: %+v", shop)
	}
	// The earlier committed shopping suggestion (another line) is untouched.
	if n := len(ofKind(g, application.Shopping, application.Committed)); n != 1 {
		t.Fatalf("%d committed shopping suggestions", n)
	}
}

func TestReplanNeedsTheCurrentVersion(t *testing.T) {
	r, g := started(t)
	_, err := r.svc.Replan(ctx, r.a, g.ID, g.Version+5, 1, domain.Buy)
	is(t, err, application.ErrConflict)
}

func TestTheReturnTripIsReconciledOnceHoweverOftenItIsReplayed(t *testing.T) {
	r, g := started(t)
	shop := open(t, g, application.Shopping)
	must(r.svc.Commit(ctx, r.a, shop.ID))
	r.trips.set("trip-line-1", shop.RequirementRef, bought, 50, 30)
	for i := 0; i < 3; i++ {
		g = must(r.svc.Refresh(ctx, r.a, g.ID))
		b := line(t, g, bought)
		if b.Received != 30 || b.NeededNow != 30 || b.StillToBuy != 20 {
			t.Fatalf("replay %d: %+v", i, b)
		}
		// Part delivered is not a reason to call the committed trip outdated.
		if len(g.Exceptions) != 0 {
			t.Fatalf("exceptions: %+v", g.Exceptions)
		}
	}
	r.trips.set("trip-line-1", shop.RequirementRef, bought, 50, 50)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if b := line(t, g, bought); b.Received != 50 || b.StillToBuy != 0 {
		t.Fatalf("%+v", b)
	}
	if s := suggestion(g, shop.ID); s.Status != application.Fulfilled {
		t.Fatalf("suggestion: %+v", s)
	}
	// A smaller total replayed later never lowers what was received.
	r.trips.set("trip-line-1", shop.RequirementRef, bought, 50, 10)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if line(t, g, bought).Received != 50 {
		t.Fatalf("received fell to %d", line(t, g, bought).Received)
	}
}

func TestATripLineForAnotherTypeIsNotCounted(t *testing.T) {
	r, g := started(t)
	shop := open(t, g, application.Shopping)
	r.trips.set("trip-line-9", shop.RequirementRef, pi, 50, 50)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if line(t, g, bought).Received != 0 {
		t.Fatalf("%+v", line(t, g, bought))
	}
}

func TestAConfirmedPickupAfterCommitIsReceivedOnceAndNeverByTwoGoals(t *testing.T) {
	r, g := started(t)
	pickup := open(t, g, application.Pickup)
	must(r.svc.Commit(ctx, r.a, pickup.ID))
	// Before the commit: not ours.
	r.col.pickup("early", pi, 40, start-1)
	r.col.pickup("p1", pi, 100, start+day)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if line(t, g, pi).Received != 100 {
		t.Fatalf("%+v", line(t, g, pi))
	}
	if p := suggestion(g, pickup.ID); p.Status != application.Fulfilled || p.Received != 100 {
		t.Fatalf("pickup: %+v", p)
	}
	// A second goal wanting the same type cannot claim pickup p1 again.
	r.col.forecast(pi, 100, nil)
	second := goal()
	second.Name, second.ProductTypeID = "Second", product+1
	s := must(r.svc.CreateGoal(ctx, r.a, second))
	s = must(r.svc.Refresh(ctx, r.a, s.ID))
	pickup2 := ofKind(s, application.Pickup, application.Open)
	if len(pickup2) == 0 {
		t.Fatalf("the second goal has no pickup suggestion: %+v", s.Suggestions)
	}
	must(r.svc.Commit(ctx, r.a, pickup2[0].ID))
	s = must(r.svc.Refresh(ctx, r.a, s.ID))
	if line(t, s, pi).Received != 0 {
		t.Fatalf("the second goal received %d from a pickup already attributed", line(t, s, pi).Received)
	}
}

func TestTheInstallConsumesTheInputsOnceAndOnlyDeliveredSurplusIsExported(t *testing.T) {
	r, g := started(t)
	inputs := map[id.Type]uint64{pi: 100, bought: 50}
	// Reserved by industry: the held inputs count as in hand.
	r.plans.set("plan-1", industry.Reserved, inputs, nil)
	g = must(r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "plan-1"))
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if g.InputsConsumed {
		t.Fatal("consumed while only reserved")
	}
	if b := line(t, g, bought); b.NeededNow != 50 || b.StillToBuy != 0 {
		t.Fatalf("%+v", b)
	}

	r.plans.set("plan-1", industry.Running, inputs, nil)
	for i := 0; i < 3; i++ {
		g = must(r.svc.Refresh(ctx, r.a, g.ID))
		if !g.InputsConsumed {
			t.Fatal("not consumed once installed")
		}
		for _, l := range g.Lines {
			if l.NeededNow+l.ExpectedLocally+l.StillToBuy != 0 {
				t.Fatalf("a consumed goal still needs %+v", l)
			}
		}
		for _, s := range g.Suggestions {
			if s.Status == application.Open {
				t.Fatalf("an open suggestion survives the install: %+v", s)
			}
		}
	}

	// Finished but undelivered: no surplus to export.
	r.plans.set("plan-1", industry.Finished, inputs, nil)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if g.SurplusExportable != 0 {
		t.Fatalf("surplus %d", g.SurplusExportable)
	}
	_, err := r.svc.ExportSurplus(ctx, r.a, g.ID, 1, "k1")
	var ex *application.Exceeds
	if !errors.As(err, &ex) || ex.Available != 0 {
		t.Fatalf("got %v", err)
	}

	// Delivered 3 for a goal of 2: one unit of surplus.
	three := uint64(3)
	r.plans.set("plan-1", industry.Delivered, nil, &three)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if g.State != application.GoalCompleted || g.DeliveredOutput == nil || *g.DeliveredOutput != 3 || g.SurplusExportable != 1 {
		t.Fatalf("%+v", g)
	}
	g = must(r.svc.ExportSurplus(ctx, r.a, g.ID, 1, "k1"))
	if g.Exported != 1 || g.SurplusExportable != 0 {
		t.Fatalf("%+v", g)
	}
	// The same key again is a replay; a new key finds nothing left.
	g = must(r.svc.ExportSurplus(ctx, r.a, g.ID, 1, "k1"))
	if g.Exported != 1 {
		t.Fatalf("a replay exported again: %d", g.Exported)
	}
	_, err = r.svc.ExportSurplus(ctx, r.a, g.ID, 1, "k2")
	if !errors.As(err, &ex) || ex.Available != 0 {
		t.Fatalf("got %v", err)
	}
	_, err = r.svc.ExportSurplus(ctx, r.a, g.ID, 2, "k1")
	is(t, err, application.ErrConflict)
}

func TestEditingTheGoalNeverCancelsACommittedSuggestion(t *testing.T) {
	r, g := started(t)
	shop, pickup := open(t, g, application.Shopping), open(t, g, application.Pickup)
	must(r.svc.Commit(ctx, r.a, shop.ID))
	for i := 0; i < 2; i++ {
		must(r.svc.Refresh(ctx, r.a, g.ID))
	}
	g = must(r.svc.Overview(ctx, r.a)).Goals[0]
	// The bought input goes from 50 to 80, the PI line is dropped.
	edited := must(r.svc.EditGoal(ctx, r.a, g.ID, g.Version, application.GoalEdit{Name: "Renamed", Units: 2,
		Lines: []application.LineSpec{{TypeID: bought, Quantity: 80, Policy: domain.Buy}}}))
	if c := suggestion(edited, shop.ID); c.Status != application.Committed || c.Quantity != 50 {
		t.Fatalf("committed suggestion: %+v", c)
	}
	if p := suggestion(edited, pickup.ID); p.Status != application.Superseded {
		t.Fatalf("open ones are superseded: %+v", p)
	}
	var outdated bool
	for _, e := range edited.Exceptions {
		outdated = outdated || e.Kind == application.CommittedOutdated
	}
	if !outdated {
		t.Fatalf("exceptions: %+v", edited.Exceptions)
	}
	for i := 0; i < 3; i++ {
		again := must(r.svc.Refresh(ctx, r.a, g.ID))
		if c := suggestion(again, shop.ID); c.Status != application.Committed {
			t.Fatalf("committed suggestion: %+v", c)
		}
		// The new revision gets its own open suggestion, once.
		if n := len(ofKind(again, application.Shopping, application.Open)); n != 1 {
			t.Fatalf("%d open shopping suggestions", n)
		}
	}
}

func TestAnEditWithAStaleVersionIsAConflict(t *testing.T) {
	r, g := started(t)
	edit := application.GoalEdit{Name: "x", Units: 1, Lines: goal().Lines}
	must(r.svc.EditGoal(ctx, r.a, g.ID, g.Version, edit))
	_, err := r.svc.EditGoal(ctx, r.a, g.ID, g.Version, edit)
	is(t, err, application.ErrConflict)
}

func TestSuggestionsSwitchOffOnTheirOwnAndGoalsKeepWorking(t *testing.T) {
	r, g := started(t)
	pickup := open(t, g, application.Pickup)
	must(r.svc.Commit(ctx, r.a, pickup.ID))
	off := r.service(false)
	g = must(off.Refresh(ctx, r.a, g.ID))
	// Positions are still computed; open suggestions are closed; the committed one stays.
	if line(t, g, bought).StillToBuy != 50 {
		t.Fatalf("%+v", line(t, g, bought))
	}
	for _, s := range g.Suggestions {
		if s.Status == application.Open {
			t.Fatalf("an open suggestion with suggestions off: %+v", s)
		}
	}
	if len(ofKind(g, application.Pickup, application.Committed)) != 1 {
		t.Fatalf("%+v", g.Suggestions)
	}
	if must(off.Overview(ctx, r.a)).SuggestionsEnabled {
		t.Fatal("overview says suggestions are on")
	}
	// New goals work, and still make no suggestions; commit is refused.
	other := goal()
	other.ProductTypeID = product + 1
	r.clk.Advance(5 * time.Millisecond)
	created := must(off.CreateGoal(ctx, r.a, other))
	created = must(off.Refresh(ctx, r.a, created.ID))
	if len(created.Suggestions) != 0 {
		t.Fatalf("suggestions: %+v", created.Suggestions)
	}
	_, err := off.Commit(ctx, r.a, pickup.ID)
	is(t, err, application.ErrSuggestionsOff)
	// Receipts are not suggestions: they still work.
	r.trips.set("t1", application.RequirementRef(g.ID, 2, 1), bought, 50, 20)
	g = must(off.Refresh(ctx, r.a, g.ID))
	if line(t, g, bought).Received != 20 {
		t.Fatalf("%+v", line(t, g, bought))
	}
	// Switching back on regenerates.
	g = must(r.service(true).Refresh(ctx, r.a, g.ID))
	if open(t, g, application.Shopping).Quantity != 30 {
		t.Fatalf("%+v", g.Suggestions)
	}
}

func TestGoalsCompeteForStockInCreationOrder(t *testing.T) {
	r := setup(t)
	r.inv.set(bought, 60)
	a := goal()
	a.Lines = []application.LineSpec{{TypeID: bought, Quantity: 50, Policy: domain.Buy}}
	b := a
	b.Name, b.ProductTypeID = "B", product+1
	ga := must(r.svc.CreateGoal(ctx, r.a, a))
	r.clk.Advance(5 * time.Millisecond)
	gb := must(r.svc.CreateGoal(ctx, r.a, b))
	var pa, pb application.LinePosition
	for _, g := range must(r.svc.Overview(ctx, r.a)).Goals {
		switch g.ID {
		case ga.ID:
			pa = line(t, g, bought)
		case gb.ID:
			pb = line(t, g, bought)
		}
	}
	if pa.NeededNow != 50 || pa.StillToBuy != 0 || pb.NeededNow != 10 || pb.StillToBuy != 40 {
		t.Fatalf("first %+v second %+v", pa, pb)
	}
}

func TestBadGoalsAreRefused(t *testing.T) {
	r := setup(t)
	bad := map[string]func(g *application.NewGoal){
		"blank name":     func(g *application.NewGoal) { g.Name = "  " },
		"no units":       func(g *application.NewGoal) { g.Units = 0 },
		"no lines":       func(g *application.NewGoal) { g.Lines = nil },
		"zero quantity":  func(g *application.NewGoal) { g.Lines[0].Quantity = 0 },
		"too many units": func(g *application.NewGoal) { g.Units = application.MaxQuantity + 1 },
		"twice":          func(g *application.NewGoal) { g.Lines[1].TypeID = g.Lines[0].TypeID },
		"its own input":  func(g *application.NewGoal) { g.Lines[0].TypeID = g.ProductTypeID },
		"bad policy":     func(g *application.NewGoal) { g.Lines[0].Policy = "maybe" },
		"line breaks":    func(g *application.NewGoal) { g.Name = "a\nb" },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			g := goal()
			mutate(&g)
			_, err := r.svc.CreateGoal(ctx, r.a, g)
			var invalid application.Invalid
			if !errors.As(err, &invalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_goals`); n != 0 {
		t.Fatalf("%d goals after refusals", n)
	}
}

func TestARecipeCycleAcrossGoalsIsRefused(t *testing.T) {
	r := setup(t)
	// Goal A: product 1230 needs 2000. Goal B: product 2000 needs 1230 would close the loop.
	must(r.svc.CreateGoal(ctx, r.a, goal()))
	b := goal()
	b.ProductTypeID = pi
	b.Lines = []application.LineSpec{{TypeID: product, Quantity: 1, Policy: domain.Buy}}
	_, err := r.svc.CreateGoal(ctx, r.a, b)
	var invalid application.Invalid
	if !errors.As(err, &invalid) || !strings.Contains(string(invalid), "itself") {
		t.Fatalf("got %v", err)
	}
	// Another workspace's goals are not part of this workspace's graph.
	if _, err := r.svc.CreateGoal(ctx, r.b, b); err != nil {
		t.Fatalf("the same goal in another workspace: %v", err)
	}
}

func TestAnEditCannotCloseARecipeCycleEither(t *testing.T) {
	r := setup(t)
	must(r.svc.CreateGoal(ctx, r.a, goal()))
	b := goal()
	b.ProductTypeID = pi
	b.Lines = []application.LineSpec{{TypeID: 3000, Quantity: 1, Policy: domain.Buy}}
	gb := must(r.svc.CreateGoal(ctx, r.a, b))
	_, err := r.svc.EditGoal(ctx, r.a, gb.ID, gb.Version, application.GoalEdit{Name: "B", Units: 1,
		Lines: []application.LineSpec{{TypeID: product, Quantity: 1, Policy: domain.Buy}}})
	var invalid application.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("got %v", err)
	}
}

func TestAnotherWorkspaceCannotSeeOrChangeAGoal(t *testing.T) {
	r, g := started(t)
	_, err := r.svc.Refresh(ctx, r.b, g.ID)
	is(t, err, application.ErrNotFound)
	_, err = r.svc.CancelGoal(ctx, r.b, g.ID, g.Version)
	is(t, err, application.ErrNotFound)
	_, err = r.svc.Commit(ctx, r.b, open(t, g, application.Shopping).ID)
	is(t, err, application.ErrNotFound)
	_, err = r.svc.Replan(ctx, r.b, g.ID, g.Version, 1, domain.Buy)
	is(t, err, application.ErrNotFound)
	_, err = r.svc.EditGoal(ctx, r.b, g.ID, g.Version, application.GoalEdit{Name: "x", Units: 1, Lines: goal().Lines})
	is(t, err, application.ErrNotFound)
	_, err = r.svc.ExportSurplus(ctx, r.b, g.ID, 1, "k")
	is(t, err, application.ErrNotFound)
	if n := len(must(r.svc.Overview(ctx, r.b)).Goals); n != 0 {
		t.Fatalf("the other workspace sees %d goals", n)
	}
	if got := must(r.svc.Refresh(ctx, r.a, g.ID)); got.State != application.GoalActive {
		t.Fatalf("the owner's goal changed: %+v", got)
	}
}

func TestCancellingAGoalKeepsCommittedSuggestions(t *testing.T) {
	r, g := started(t)
	shop := open(t, g, application.Shopping)
	must(r.svc.Commit(ctx, r.a, shop.ID))
	g = must(r.svc.CancelGoal(ctx, r.a, g.ID, g.Version))
	if g.State != application.GoalCancelled || len(ofKind(g, application.Shopping, application.Committed)) != 1 {
		t.Fatalf("%+v", g)
	}
	for _, s := range g.Suggestions {
		if s.Status == application.Open {
			t.Fatalf("an open suggestion after cancel: %+v", s)
		}
	}
	// A cancelled goal is not edited, replanned or cancelled again.
	_, err := r.svc.CancelGoal(ctx, r.a, g.ID, g.Version)
	is(t, err, application.ErrConflict)
}

func TestCommittingTwiceIsSafeAndASupersededSuggestionIsAConflict(t *testing.T) {
	r, g := started(t)
	shop := open(t, g, application.Shopping)
	must(r.svc.Commit(ctx, r.a, shop.ID))
	g = must(r.svc.Commit(ctx, r.a, shop.ID))
	if s := suggestion(g, shop.ID); s.Status != application.Committed {
		t.Fatalf("%+v", s)
	}
	pickup := open(t, g, application.Pickup)
	g = must(r.svc.CancelGoal(ctx, r.a, g.ID, g.Version))
	_, err := r.svc.Commit(ctx, r.a, pickup.ID)
	is(t, err, application.ErrConflict)
	_, err = r.svc.Commit(ctx, r.a, "00000000000000000000000000000000")
	is(t, err, application.ErrNotFound)
}

type down struct{ err error }

func (d down) Expected(context.Context, id.Workspace) ([]colonies.ExpectedLine, error) {
	return nil, d.err
}

func TestAPortFailureIsReportedNotTreatedAsAnEmptyForecast(t *testing.T) {
	r := setup(t)
	svc := r.serviceWith(down{errors.New("colonies: sql details")}, true)
	g := must(svc.CreateGoal(ctx, r.a, goal()))
	_, err := svc.Refresh(ctx, r.a, g.ID)
	is(t, err, application.ErrUnavailable)
	if strings.Contains(err.Error(), "sql details") {
		t.Fatalf("the cause leaked: %v", err)
	}
	// Nothing was written for the goal, and the change that did happen is still shown.
	if n := r.count(`SELECT COUNT(*) FROM planning_suggestions`); n != 0 {
		t.Fatalf("%d suggestions written on a failed refresh", n)
	}
}

func TestAChangeIsStillShownWhenTheNeighboursAreDown(t *testing.T) {
	r := setup(t)
	svc := r.serviceWith(down{errors.New("down")}, true)
	g, err := svc.CreateGoal(ctx, r.a, goal())
	if err != nil || g.Name != "Test build" || len(g.Lines) != 2 || g.Lines[0].StillToBuy != 0 {
		t.Fatalf("the created goal must come back as stored: %+v %v", g, err)
	}
}

func TestTheErasersRemoveEveryRowOfAWorkspaceAndOnlyThat(t *testing.T) {
	r, g := started(t)
	must(r.svc.Commit(ctx, r.a, open(t, g, application.Shopping).ID))
	r.trips.set("t1", application.RequirementRef(g.ID, 2, 1), bought, 50, 5)
	must(r.svc.Refresh(ctx, r.a, g.ID))
	other := goal()
	other.ProductTypeID = product + 7
	must(r.svc.CreateGoal(ctx, r.b, other))
	three := uint64(3)
	r.plans.set("plan-x", industry.Delivered, nil, &three)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	g = must(r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "plan-x"))
	must(r.svc.Refresh(ctx, r.a, g.ID))
	must(r.svc.ExportSurplus(ctx, r.a, g.ID, 1, "k"))
	tables := []string{"planning_goals", "planning_lines", "planning_suggestions", "planning_receipts", "planning_exports"}
	for _, tbl := range tables {
		if r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA) == 0 {
			t.Fatalf("%s has no rows to erase: the test proves nothing", tbl)
		}
	}
	eraser := application.NewEraser(r.store)
	if eraser.Module() != "planning" {
		t.Fatalf("module %q", eraser.Module())
	}
	n, err := eraser.EraseWorkspace(ctx, r.a.Workspace())
	if err != nil || n != 1 {
		t.Fatalf("erased %d goals: %v", n, err)
	}
	for _, tbl := range tables {
		if left := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
	}
	if n := len(must(r.svc.Overview(ctx, r.b)).Goals); n != 1 {
		t.Fatalf("the other workspace has %d goals", n)
	}
	if n, err := eraser.EraseWorkspace(ctx, r.a.Workspace()); err != nil || n != 0 {
		t.Fatalf("a second erase: %d %v", n, err)
	}
}

// Deleting the workspace row removes the planning rows through the foreign keys, whatever the
// eraser did.
func TestDeletingTheWorkspaceRowRemovesPlanningRows(t *testing.T) {
	r, g := started(t)
	must(r.svc.Commit(ctx, r.a, open(t, g, application.Shopping).ID))
	other := goal()
	other.ProductTypeID = product + 7
	must(r.svc.CreateGoal(ctx, r.b, other))
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for _, tbl := range []string{"planning_goals", "planning_lines", "planning_suggestions", "planning_receipts", "planning_exports"} {
		if left := r.count("SELECT COUNT(*) FROM " + tbl + " WHERE workspace_id = '" + wsA + "'"); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
	}
	if r.count(`SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, wsB) != 1 {
		t.Fatal("the other workspace lost its goal")
	}
	// A deleted workspace has no goals, and a write to it is not found.
	_, err := r.svc.CreateGoal(ctx, r.a, goal())
	is(t, err, application.ErrNotFound)
}

func TestTwoRacingExportsOfTheLastUnitLetOneWin(t *testing.T) {
	r, g := started(t)
	three := uint64(3)
	r.plans.set("plan-1", industry.Delivered, nil, &three)
	g = must(r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "plan-1"))
	svc := r.service(true)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, key := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = svc.ExportSurplus(ctx, r.a, g.ID, 1, key)
		}()
	}
	wg.Wait()
	wins := 0
	for _, e := range errs {
		if e == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d exports won: %v", wins, errs)
	}
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if g.Exported != 1 || g.SurplusExportable != 0 {
		t.Fatalf("%+v", g)
	}
}

func TestAnOlderDeliveryDoesNotFinishANewSuggestionForTheSameLine(t *testing.T) {
	r, g := started(t)
	shop := open(t, g, application.Shopping)
	must(r.svc.Commit(ctx, r.a, shop.ID))
	r.trips.set("trip-line-1", shop.RequirementRef, bought, 50, 50)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if line(t, g, bought).Received != 50 {
		t.Fatalf("%+v", line(t, g, bought))
	}
	// The need grows from 50 to 80: 30 are still to buy and the new suggestion says so.
	g = must(r.svc.EditGoal(ctx, r.a, g.ID, g.Version, application.GoalEdit{Name: "Renamed", Units: 2, Lines: []application.LineSpec{
		{TypeID: pi, Quantity: 100, Policy: domain.Wait}, {TypeID: bought, Quantity: 80, Policy: domain.Buy}}}))
	next := open(t, g, application.Shopping)
	if next.Quantity != 30 {
		t.Fatalf("%+v", next)
	}
	must(r.svc.Commit(ctx, r.a, next.ID))
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if s := suggestion(g, next.ID); s.Status != application.Committed {
		t.Fatalf("finished by the older delivery: %+v", s)
	}
	r.trips.set("trip-line-2", next.RequirementRef, bought, 30, 30)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if s := suggestion(g, next.ID); s.Status != application.Fulfilled || line(t, g, bought).Received != 80 {
		t.Fatalf("%+v %+v", s, line(t, g, bought))
	}
}

func TestOneIndustryPlanBacksOneGoal(t *testing.T) {
	r, g := started(t)
	ten := uint64(10)
	r.plans.set("plan-1", industry.Delivered, nil, &ten)
	must(r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "plan-1"))
	r.clk.Advance(5 * time.Millisecond)
	second := must(r.svc.CreateGoal(ctx, r.a, goal()))
	_, err := r.svc.LinkPlan(ctx, r.a, second.ID, second.Version, "plan-1")
	var invalid application.Invalid
	if !errors.As(err, &invalid) || !strings.Contains(string(invalid), "another goal") {
		t.Fatalf("got %v", err)
	}
}

func TestLinkingNeedsAPlanOfTheGoalsProductThatIsNotCancelled(t *testing.T) {
	r, g := started(t)
	_, err := r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "nope")
	is(t, err, application.ErrNotFound)
	r.plans.set("cancelled", industry.Cancelled, nil, nil)
	_, err = r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "cancelled")
	var invalid application.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("got %v", err)
	}
	// A plan that is cancelled after linking unlinks itself.
	r.plans.set("later", industry.Reserved, nil, nil)
	g = must(r.svc.LinkPlan(ctx, r.a, g.ID, g.Version, "later"))
	if g.PlanID == nil || *g.PlanID != "later" {
		t.Fatalf("%+v", g.PlanID)
	}
	r.plans.set("later", industry.Cancelled, nil, nil)
	g = must(r.svc.Refresh(ctx, r.a, g.ID))
	if g.PlanID != nil {
		t.Fatalf("still linked: %v", *g.PlanID)
	}
}

func TestConcurrentGoalsCannotCloseARecipeCycle(t *testing.T) {
	r := setup(t)
	a, b := goal(), goal()
	a.ProductTypeID, a.Lines = product, []application.LineSpec{{TypeID: pi, Quantity: 1, Policy: domain.Buy}}
	b.ProductTypeID, b.Lines = pi, []application.LineSpec{{TypeID: product, Quantity: 1, Policy: domain.Buy}}
	svc := r.service(true)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, g := range []application.NewGoal{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = svc.CreateGoal(ctx, r.a, g)
		}()
	}
	wg.Wait()
	wins := 0
	for _, e := range errs {
		if e == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d goals were created: %v", wins, errs)
	}
}

func TestARefreshComputedFromOlderStateIsRejectedOnceANewerOneWrote(t *testing.T) {
	r, g := started(t)
	four := uint64(4)
	w := application.RefreshWrite{DeliveredOutput: &four}
	now := clock.Millis(start)
	if err := r.store.ApplyRefresh(ctx, r.a.Workspace(), g.ID, g.Version, w, now); err != nil {
		t.Fatal(err)
	}
	is(t, r.store.ApplyRefresh(ctx, r.a.Workspace(), g.ID, g.Version, w, now), application.ErrConflict)
	// A refresh that writes nothing leaves the version where it was.
	snap := must(r.store.Snapshot(ctx, r.a.Workspace()))
	v := snap.Goals[0].Version
	if err := r.store.ApplyRefresh(ctx, r.a.Workspace(), g.ID, v, application.RefreshWrite{}, now); err != nil {
		t.Fatal(err)
	}
	if got := must(r.store.Snapshot(ctx, r.a.Workspace())).Goals[0].Version; got != v {
		t.Fatalf("an empty refresh moved the version from %d to %d", v, got)
	}
}

// A pickup already attributed to one goal is never attributed to another by the store either.
func TestAReceiptRecordBelongsToOneGoalForGood(t *testing.T) {
	r, g := started(t)
	other := goal()
	other.ProductTypeID = product + 1
	g2 := must(r.svc.CreateGoal(ctx, r.a, other))
	ws := r.a.Workspace()
	now := clock.Millis(start)
	first := application.RefreshWrite{Receipts: []application.ReceiptWrite{{LineNo: 1, Kind: application.FromPickup, SourceID: "p1", Quantity: 10}}}
	version := func(goal string) uint64 {
		for _, x := range must(r.store.Snapshot(ctx, ws)).Goals {
			if x.ID == goal {
				return x.Version
			}
		}
		t.Fatal("no such goal")
		return 0
	}
	if err := r.store.ApplyRefresh(ctx, ws, g.ID, version(g.ID), first, now); err != nil {
		t.Fatal(err)
	}
	stolen := application.RefreshWrite{Receipts: []application.ReceiptWrite{{LineNo: 1, Kind: application.FromPickup, SourceID: "p1", Quantity: 99}}}
	if err := r.store.ApplyRefresh(ctx, ws, g2.ID, version(g2.ID), stolen, now); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_receipts WHERE source_id = 'p1' AND goal_id = $1 AND quantity = 10`, g.ID); n != 1 {
		t.Fatal("the first goal lost its receipt")
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_receipts WHERE source_id = 'p1'`); n != 1 {
		t.Fatalf("%d receipts for one record", n)
	}
}

func TestTheLimitsOfGoalsAndAnUnknownWorkspace(t *testing.T) {
	// Tree goals count towards the cap (ADR 0046), so it is 200 and not the 100 of P08.
	if application.MaxActiveGoals != 200 {
		t.Fatalf("the active goal cap is %d, want 200", application.MaxActiveGoals)
	}
	r := setup(t)
	for i := 0; i < application.MaxActiveGoals; i++ {
		g := goal()
		g.ProductTypeID = id.Type(10_000 + i)
		g.Lines = []application.LineSpec{{TypeID: 9, Quantity: 1, Policy: domain.Buy}}
		r.clk.Advance(time.Millisecond)
		must(r.svc.CreateGoal(ctx, r.a, g))
	}
	extra := goal()
	extra.ProductTypeID = 99_999
	_, err := r.svc.CreateGoal(ctx, r.a, extra)
	var invalid application.Invalid
	if !errors.As(err, &invalid) || !strings.Contains(string(invalid), "Too many") {
		t.Fatalf("got %v", err)
	}
	if _, err := r.svc.CreateGoal(ctx, r.b, extra); err != nil {
		t.Fatalf("another workspace has its own limit: %v", err)
	}
}

// A retired line keeps its number: a type added again later is a new line, so an old reference
// can never name the new one.
func TestLineNumbersAreStableAndNeverReused(t *testing.T) {
	r, g := started(t)
	third := id.Type(3000)
	with := func(g application.GoalView, specs ...application.LineSpec) application.GoalView {
		return must(r.svc.EditGoal(ctx, r.a, g.ID, g.Version, application.GoalEdit{Name: g.Name, Units: g.Units, Lines: specs}))
	}
	pickup := application.LineSpec{TypeID: pi, Quantity: 100, Policy: domain.Wait}
	buy := application.LineSpec{TypeID: bought, Quantity: 50, Policy: domain.Buy}
	g = with(g, pickup, buy, application.LineSpec{TypeID: third, Quantity: 5, Policy: domain.Buy})
	if n := line(t, g, third).LineNo; n != 3 {
		t.Fatalf("the new input is line %d, want 3", n)
	}
	g = with(g, pickup, buy)
	if len(g.Lines) != 2 {
		t.Fatalf("a retired line is still listed: %+v", g.Lines)
	}
	g = with(g, pickup, buy, application.LineSpec{TypeID: third, Quantity: 5, Policy: domain.Buy})
	if n := line(t, g, third).LineNo; n != 4 {
		t.Fatalf("the same type added again is line %d, want 4", n)
	}
	if line(t, g, pi).LineNo != 1 || line(t, g, bought).LineNo != 2 || line(t, g, pi).Revision != 1 {
		t.Fatalf("unchanged lines moved: %+v", g.Lines)
	}
	// A changed quantity or policy raises the revision.
	g = with(g, application.LineSpec{TypeID: pi, Quantity: 100, Policy: domain.Buy}, buy)
	if line(t, g, pi).Revision != 2 || line(t, g, bought).Revision != 1 {
		t.Fatalf("revisions: %+v", g.Lines)
	}
}
