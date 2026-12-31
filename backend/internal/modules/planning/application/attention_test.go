package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func goal(state application.GoalState, exceptions []application.ExceptionView, revision uint32) application.GoalView {
	return application.GoalView{ID: "g1", Name: "Two Hulks", State: state, Version: 1,
		Lines:      []application.LinePosition{{LineNo: 1, Revision: revision, TypeID: 34, Quantity: 10, Policy: domain.Wait, StillToBuy: 10, Blocked: true}},
		Exceptions: exceptions}
}

func missed() application.ExceptionView {
	return application.ExceptionView{GoalID: "g1", LineNo: 1, Kind: application.MissedPickup}
}

func TestEachExceptionIsABlockedGoalItemWithAStableKey(t *testing.T) {
	g := goal(application.GoalActive, []application.ExceptionView{missed()}, 1)
	a := application.AttentionItems([]application.GoalView{g})
	b := application.AttentionItems([]application.GoalView{g})
	if len(a) != 1 || a[0].Band != attention.Blocked || a[0].Link != "/app/planning" || a[0].Title != "Two Hulks" || a[0].Source != "planning" {
		t.Fatalf("items: %+v", a)
	}
	if a[0].Key != b[0].Key || a[0].Key != "planning:g1:1:missed" {
		t.Fatalf("key %q is not stable", a[0].Key)
	}
}

func TestBothExceptionKindsGetDifferentKeysAndWording(t *testing.T) {
	outdated := application.ExceptionView{GoalID: "g1", LineNo: 1, Kind: application.CommittedOutdated}
	items := application.AttentionItems([]application.GoalView{goal(application.GoalActive, []application.ExceptionView{missed(), outdated}, 1)})
	if len(items) != 2 || items[0].Key == items[1].Key || *items[0].Detail == *items[1].Detail {
		t.Fatalf("items: %+v", items)
	}
}

func TestReplanningRaisesTheRevisionAndSoTheEvidence(t *testing.T) {
	before := application.AttentionItems([]application.GoalView{goal(application.GoalActive, []application.ExceptionView{missed()}, 1)})
	after := application.AttentionItems([]application.GoalView{goal(application.GoalActive, []application.ExceptionView{missed()}, 2)})
	if before[0].Evidence == after[0].Evidence || before[0].Evidence != "missed;rev=1" {
		t.Fatalf("evidence %q then %q", before[0].Evidence, after[0].Evidence)
	}
}

func TestGoalsWithoutExceptionsOrNotActiveHaveNoItem(t *testing.T) {
	if n := len(application.AttentionItems([]application.GoalView{goal(application.GoalActive, nil, 1)})); n != 0 {
		t.Fatalf("%d items for a goal without exceptions", n)
	}
	if n := len(application.AttentionItems([]application.GoalView{goal(application.GoalCancelled, []application.ExceptionView{missed()}, 1)})); n != 0 {
		t.Fatalf("%d items for a cancelled goal", n)
	}
}

type lister struct {
	ov  application.Overview
	err error
	n   int
}

func (l *lister) Overview(context.Context, actor.Actor) (application.Overview, error) {
	l.n++
	return l.ov, l.err
}

func TestTheSourceReadsTheOverviewAndHidesAFailure(t *testing.T) {
	a := actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	l := &lister{ov: application.Overview{Goals: []application.GoalView{goal(application.GoalActive, []application.ExceptionView{missed()}, 1)}}}
	src := application.NewAttention(l)
	if src.Module() != "planning" {
		t.Fatalf("module %q", src.Module())
	}
	items, err := src.Items(context.Background(), a)
	if err != nil || len(items) != 1 || l.n != 1 {
		t.Fatalf("items %+v err %v reads %d", items, err, l.n)
	}
	l.err = errors.New("boom: sql details")
	if _, err := src.Items(context.Background(), a); !errors.Is(err, attention.ErrUnavailable) || err.Error() != attention.ErrUnavailable.Error() {
		t.Fatalf("a failure must read as unavailable without its cause: %v", err)
	}
	l.err = context.Canceled
	if _, err := src.Items(context.Background(), a); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller stays cancelled: %v", err)
	}
}

// A purchase the pilot committed to, for a part the tree now builds, says so in words the pilot can
// act on: how much was bought, of what, and that the plan now builds it.
func TestACommittedPurchaseOfAPartTheTreeNowBuildsIsNamedInTheItem(t *testing.T) {
	g := application.GoalView{ID: "g1", Name: "Build 5000", State: application.GoalActive, Version: 3,
		Lines: []application.LinePosition{{LineNo: 4, Revision: 2, TypeID: 5100, Quantity: 2, Policy: domain.Build, BuildGoal: "c1", ToBuild: 1, Received: 1}},
		Suggestions: []application.SuggestionView{{ID: "s1", LineNo: 4, LineRevision: 1, TypeID: 5100, Kind: application.Shopping,
			Quantity: 2, Status: application.Committed}},
		Exceptions: []application.ExceptionView{{GoalID: "g1", LineNo: 4, Kind: application.CommittedOutdated}}}
	items := application.AttentionItems([]application.GoalView{g})
	if len(items) != 1 || items[0].Key != "planning:g1:4:outdated" {
		t.Fatalf("items: %+v", items)
	}
	want := "You committed to buy 2 of item 5100. The plan now builds it; goods that arrive still count."
	if items[0].Detail == nil || *items[0].Detail != want {
		t.Fatalf("detail %v, want %q", items[0].Detail, want)
	}
	// Any other outdated commitment keeps the general wording.
	g.Lines[0].Policy, g.Lines[0].BuildGoal = domain.Buy, ""
	if d := application.AttentionItems([]application.GoalView{g})[0].Detail; d == nil || *d == want {
		t.Fatalf("a line that is not built keeps the general wording: %v", d)
	}
}
