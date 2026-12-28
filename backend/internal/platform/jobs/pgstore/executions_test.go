package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

func executions(t *testing.T) (env, *pgstore.Executions) {
	t.Helper()
	e := setup(t)
	return e, pgstore.NewExecutions(e.pool)
}

type execRow struct {
	status            string
	started           int64
	finished, retryAt *int64
	category, message *string
}

func readExec(t *testing.T, e env, jobID string, attempt int) execRow {
	t.Helper()
	var r execRow
	err := pgtest.Connect(t, e.db).QueryRow(context.Background(),
		`SELECT status, started_at, finished_at, retry_at, error_category, error_message FROM job_executions WHERE job_id = $1 AND attempt = $2`,
		jobID, attempt).Scan(&r.status, &r.started, &r.finished, &r.retryAt, &r.category, &r.message)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStartRecordsARunningAttemptAndIsIdempotentWhileRunning(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	env1 := envelope(1, "k1")
	if err := x.Start(ctx, env1, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if r := readExec(t, e, uuid(1), 0); r.status != "running" || r.started != int64(e.clk.Now()) || r.finished != nil {
		t.Fatalf("%+v", r)
	}
	e.clk.Advance(time.Minute)
	if err := x.Start(ctx, env1, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if r := readExec(t, e, uuid(1), 0); r.started != int64(e.clk.Now().Plus(-time.Minute)) {
		t.Fatalf("a second start while running moved started_at: %+v", r)
	}
}

func TestFinishClosesOnlyARunningAttemptAndRecordsTheOutcome(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	env1 := envelope(1, "k1")
	_ = x.Start(ctx, env1, e.clk.Now())
	retryAt := e.clk.Now().Plus(30 * time.Second)
	long := strings.Repeat("m", 900)
	if err := x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusRetry, Category: "TransientInfra", Message: long, RetryAt: retryAt}, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	r := readExec(t, e, uuid(1), 0)
	if r.status != "retry" || r.retryAt == nil || *r.retryAt != int64(retryAt) || r.category == nil || *r.category != "TransientInfra" || len(*r.message) != 500 {
		t.Fatalf("%+v", r)
	}
	// A late second finish (a redelivery) must not overwrite a closed row.
	if err := x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if r := readExec(t, e, uuid(1), 0); r.status != "retry" {
		t.Fatalf("a closed row was overwritten: %+v", r)
	}
}

func TestStartReopensAClosedAttemptButNeverASucceededOne(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	env1 := envelope(1, "k1")
	_ = x.Start(ctx, env1, e.clk.Now())
	_ = x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusRetry, Category: "TransientInfra", Message: "x", RetryAt: 5}, e.clk.Now())
	e.clk.Advance(time.Hour)
	if err := x.Start(ctx, env1, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	r := readExec(t, e, uuid(1), 0)
	if r.status != "running" || r.started != int64(e.clk.Now()) || r.finished != nil || r.retryAt != nil || r.category != nil || r.message != nil {
		t.Fatalf("reopen left stale fields: %+v", r)
	}
	_ = x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now())
	if err := x.Start(ctx, env1, e.clk.Now().Plus(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := readExec(t, e, uuid(1), 0); r.status != "succeeded" {
		t.Fatalf("a succeeded attempt was reopened: %+v", r)
	}
}

func TestASecondSuccessForOneKeyIsAConflict(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	a, b := envelope(1, "same"), envelope(2, "same")
	_ = x.Start(ctx, a, e.clk.Now())
	_ = x.Start(ctx, b, e.clk.Now())
	if err := x.Finish(ctx, a.JobID, 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now()); err != nil {
		t.Fatal(err)
	}
	err := x.Finish(ctx, b.JobID, 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now())
	if !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if r := readExec(t, e, b.JobID, 0); r.status != "running" {
		t.Fatalf("the losing attempt changed: %+v", r)
	}
}

func TestHasSucceededSeesASuccessAndSurvivesRetentionOfItsRow(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	if ok, err := x.HasSucceeded(ctx, "k1"); err != nil || ok {
		t.Fatalf("unknown key: %v %v", ok, err)
	}
	env1 := envelope(1, "k1")
	_ = x.Start(ctx, env1, e.clk.Now())
	if ok, _ := x.HasSucceeded(ctx, "k1"); ok {
		t.Fatal("a running attempt is not a success")
	}
	_ = x.Finish(ctx, env1.JobID, 0, jobs.Outcome{Status: jobs.StatusSucceeded}, e.clk.Now())
	if ok, _ := x.HasSucceeded(ctx, "k1"); !ok {
		t.Fatal("success not seen")
	}
	// Retention deletes the row; the trigger keeps a completion guard, so a redelivery after
	// the retention window is still a duplicate.
	if _, err := pgtest.Connect(t, e.db).Exec(ctx, `DELETE FROM job_executions WHERE idempotency_key = 'k1'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := x.HasSucceeded(ctx, "k1"); !ok {
		t.Fatal("the completion guard did not survive the deletion of the execution row")
	}
}

func TestAbandonRunningBeforeClosesOnlyOldRunningAttempts(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	old, young, done := envelope(1, "old"), envelope(2, "young"), envelope(3, "done")
	start := e.clk.Now()
	_ = x.Start(ctx, old, start)
	_ = x.Start(ctx, done, start)
	_ = x.Finish(ctx, done.JobID, 0, jobs.Outcome{Status: jobs.StatusSucceeded}, start)
	e.clk.Advance(10 * time.Minute)
	_ = x.Start(ctx, young, e.clk.Now())
	n, err := x.AbandonRunningBefore(ctx, e.clk.Now().Plus(-5*time.Minute), e.clk.Now())
	if err != nil || n != 1 {
		t.Fatalf("closed %d err %v", n, err)
	}
	if r := readExec(t, e, old.JobID, 0); r.status != "failed" || r.category == nil || *r.category != "Abandoned" {
		t.Fatalf("%+v", r)
	}
	if r := readExec(t, e, young.JobID, 0); r.status != "running" {
		t.Fatalf("%+v", r)
	}
	if r := readExec(t, e, done.JobID, 0); r.status != "succeeded" {
		t.Fatalf("%+v", r)
	}
}

func TestDeleteFinishedBeforeKeepsRunningAndSucceededRows(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	for i, o := range []jobs.Status{jobs.StatusFailed, jobs.StatusDeadLettered, jobs.StatusSucceeded} {
		env := envelope(i+1, "k"+string(o))
		_ = x.Start(ctx, env, e.clk.Now())
		_ = x.Finish(ctx, env.JobID, 0, jobs.Outcome{Status: o, Category: "c", Message: "m"}, e.clk.Now())
	}
	_ = x.Start(ctx, envelope(9, "running"), e.clk.Now())
	n, err := x.DeleteFinishedBefore(ctx, e.clk.Now().Plus(time.Hour), 10)
	if err != nil || n != 2 {
		t.Fatalf("deleted %d err %v", n, err)
	}
	var left int
	_ = pgtest.Connect(t, e.db).QueryRow(ctx, `SELECT count(*) FROM job_executions`).Scan(&left)
	if left != 2 {
		t.Fatalf("%d rows left, want the running and the succeeded one", left)
	}
}

func TestStatusReportsTheRecordedStatusOfOneAttemptAndEmptyWhenThereIsNone(t *testing.T) {
	e, x := executions(t)
	ctx := context.Background()
	if st, err := x.Status(ctx, uuid(1), 0); err != nil || st != "" {
		t.Fatalf("an unknown attempt: %q %v", st, err)
	}
	_ = x.Start(ctx, envelope(1, "k1"), e.clk.Now())
	if st, _ := x.Status(ctx, uuid(1), 0); st != "running" {
		t.Fatalf("%q", st)
	}
	_ = x.Finish(ctx, uuid(1), 0, jobs.Outcome{Status: jobs.StatusRetry, Category: "TransientInfra", Message: "m", RetryAt: e.clk.Now()}, e.clk.Now())
	if st, _ := x.Status(ctx, uuid(1), 0); st != "retry" {
		t.Fatalf("%q", st)
	}
	if st, _ := x.Status(ctx, uuid(1), 1); st != "" {
		t.Fatalf("another attempt of the same job reads %q", st)
	}
}
