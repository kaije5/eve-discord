package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

func TestEvidenceCountsOutboxRowsByStatusAndQueueWithTheirOldestAge(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := enqueue(t, e, 1, "k1", jobs.Notifications)
	e.clk.Advance(time.Minute)
	enqueue(t, e, 2, "k2", jobs.Notifications)
	enqueue(t, e, 3, "k3", jobs.Maintenance)
	if err := e.out.MarkPublished(ctx, first, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := pgstore.NewEvidence(e.pool).OutboxCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []jobs.OutboxCount{
		{Status: "pending", Queue: "Maintenance", Count: 1, OldestCreatedAt: int64(e.clk.Now())},
		{Status: "pending", Queue: "Notifications", Count: 1, OldestCreatedAt: int64(e.clk.Now())},
		{Status: "published", Queue: "Notifications", Count: 1, OldestCreatedAt: int64(e.clk.Now().Plus(-time.Minute))},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestEvidenceCountsExecutionsByStatusAndJobTypeAndEnabledSchedules(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	x := pgstore.NewExecutions(e.pool)
	for n, key := range []string{"k1", "k2", "k3"} {
		if err := x.Start(ctx, envelope(n+1, key), e.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if err := x.Finish(ctx, uuid(2), 0, jobs.Outcome{Status: jobs.StatusDeadLettered, Category: "PermanentInfra", Message: "x"}, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	ev := pgstore.NewEvidence(e.pool)
	got, err := ev.ExecutionCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []jobs.ExecutionCount{
		{Status: "dead_lettered", JobType: "SendNotification", Count: 1},
		{Status: "running", JobType: "SendNotification", Count: 1},
		{Status: "succeeded", JobType: "SendNotification", Count: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if n, err := ev.EnabledSchedules(ctx); err != nil || n != 0 {
		t.Fatalf("schedules %d %v", n, err)
	}
}
