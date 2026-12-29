package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func plan(planID string, status industry.JobStatus, ends *clock.Millis) industry.PlanView {
	return industry.PlanView{ID: planID, Name: "Hulk hull", BlueprintID: "b", ProductType: 1, Runs: 1, Status: status,
		EndsAt: ends, ExpectedOutput: 1, Version: 1}
}

func at(v clock.Millis) *clock.Millis { return &v }

func TestAFinishedJobWithoutDeliveryNeedsYouNowDueAtItsEnd(t *testing.T) {
	items := application.AttentionItems([]industry.PlanView{plan("p1", industry.Finished, at(900))})
	if len(items) != 1 {
		t.Fatalf("%d items", len(items))
	}
	it := items[0]
	if it.Band != attention.NeedsNow || it.Due == nil || *it.Due != 900 || it.Key != "industry:finished:p1" ||
		it.Link != "/app/industry" || it.Title != "Hulk hull" || it.Source != "industry" {
		t.Fatalf("item = %+v", it)
	}
	// The evidence is what a stored snooze is compared with: it must match the Rust text.
	if it.Evidence != "finished;end=Some(900)" {
		t.Fatalf("evidence = %q", it.Evidence)
	}
	if none := application.AttentionItems([]industry.PlanView{plan("p2", industry.Finished, nil)}); none[0].Evidence != "finished;end=None" {
		t.Fatalf("evidence without an end = %q", none[0].Evidence)
	}
}

func TestRunningDeliveredReservedAndCancelledJobsHaveNoItem(t *testing.T) {
	items := application.AttentionItems([]industry.PlanView{
		plan("a", industry.Running, at(5)), plan("b", industry.Delivered, at(5)),
		plan("c", industry.Reserved, nil), plan("d", industry.Cancelled, nil),
	})
	if len(items) != 0 {
		t.Fatalf("items = %+v", items)
	}
}

func TestDeliveryRemovesTheItem(t *testing.T) {
	before := application.AttentionItems([]industry.PlanView{plan("p1", industry.Finished, at(900))})
	after := application.AttentionItems([]industry.PlanView{plan("p1", industry.Delivered, at(900))})
	if len(before) != 1 || len(after) != 0 {
		t.Fatalf("before %d, after %d", len(before), len(after))
	}
}

type overviewer struct {
	o   industry.Overview
	err error
}

func (o overviewer) Overview(context.Context, id.Workspace) (industry.Overview, error) {
	return o.o, o.err
}

func TestTheSourceReadsThePlansOfTheActorsWorkspace(t *testing.T) {
	src := application.NewAttention(overviewer{o: industry.Overview{Plans: []industry.PlanView{plan("p1", industry.Finished, at(1))}}})
	if src.Module() != "industry" {
		t.Fatalf("module = %q", src.Module())
	}
	items, err := src.Items(context.Background(), actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v %v", items, err)
	}
}

func TestAFailedReadIsUnavailableWithNoCauseText(t *testing.T) {
	src := application.NewAttention(overviewer{err: errors.New("db password=hunter2")})
	_, err := src.Items(context.Background(), actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if !errors.Is(err, attention.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if got := err.Error(); got != attention.ErrUnavailable.Error() {
		t.Fatalf("the error leaks a cause: %q", got)
	}
	cancelled := application.NewAttention(overviewer{err: context.Canceled})
	if _, err := cancelled.Items(context.Background(), actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}
