package app_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// eventually polls a condition of the running process. The process runs on its own goroutines and
// real time, so a bounded wait on an observable effect is the honest way to see it.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func openPool(t *testing.T, url string) *pg.Pool {
	t.Helper()
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(url), MaxConns: 2, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func envelope(n int, jobType, key string) job.Envelope {
	id := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
	return job.Envelope{JobID: id(n), JobType: jobType, SchemaVersion: 1, CreatedAt: 1, ScheduledFor: 1, CorrelationID: id(1000 + n),
		IdempotencyKey: key, Payload: []byte(`{}`)}
}

// The composition root runs the whole job path: an event written to the outbox is published to
// Redis, a registered handler runs it once, its result is stored, and /metrics shows the work.
func TestStartRunsAnOutboxEventThroughTheRegisteredHandlerAndShowsTheWork(t *testing.T) {
	e := setup(t)
	ran := make(chan job.Envelope, 4)
	opts := app.Options{Jobs: []jobs.Registration{{
		Type: "AppTestJob", Queue: jobs.Maintenance, Min: 1, Current: 1,
		Handler: func(_ context.Context, _ jobs.JobContext, env job.Envelope) error { ran <- env; return nil },
	}}}
	cfg := e.config(t, "WORKERS__OUTBOX_POLL_INTERVAL_MS", "20")
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, e.logger(), opts)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })

	pool := openPool(t, e.db.URL)
	env := envelope(1, "AppTestJob", "app-test-1")
	if _, err := pgstore.Enqueue(context.Background(), pool, "app.test", jobs.Maintenance, env, clock.System{}.Now(), clock.System{}.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ran:
		if got.JobID != env.JobID || got.IdempotencyKey != "app-test-1" {
			t.Fatalf("handler got %+v", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the handler never ran")
	}
	eventually(t, "the success to be stored and shown", func() bool {
		_, body := get(t, r, "/metrics")
		// The retention job (scheduled at once, G06.7C) completes too, so the count is at least one.
		return regexp.MustCompile(`jobs_completed_total [1-9]`).MatchString(body) && strings.Contains(body, "outbox_pending 0")
	})
	var status string
	if err := pgtest.Connect(t, e.db).QueryRow(context.Background(), `SELECT status FROM job_executions WHERE job_id = $1`, env.JobID).Scan(&status); err != nil || status != "succeeded" {
		t.Fatalf("execution %q %v", status, err)
	}
	select {
	case extra := <-ran:
		t.Fatalf("the job ran twice: %+v", extra)
	default:
	}
}

// A switched-on feature or a job type without its mandatory wiring stops start-up instead of
// leaving the process half alive.
func TestStartRefusesAJobTypeThatIsRegisteredTwice(t *testing.T) {
	e := setup(t)
	h := func(context.Context, jobs.JobContext, job.Envelope) error { return nil }
	reg := jobs.Registration{Type: "Twice", Queue: jobs.Maintenance, Min: 1, Current: 1, Handler: h}
	_, err := app.StartWith(context.Background(), e.config(t), e.logger(), app.Options{Jobs: []jobs.Registration{reg, reg}})
	if err == nil || !strings.Contains(err.Error(), "registered twice") {
		t.Fatalf("got %v", err)
	}
}

func TestMetricsShowTheEngineEvenWithoutAnyJobType(t *testing.T) {
	e := setup(t)
	r, _ := start(t, e, e.config(t))
	_, body := get(t, r, "/metrics")
	// The retention and monitoring schedules fire at start (G06.7C, G06.7E), so the values are not fixed; the series exist.
	for _, want := range []string{`jobs_completed_total \d+`, `outbox_pending \d+`, `workers_active \d+`} {
		if !regexp.MustCompile(want).MatchString(body) {
			t.Fatalf("metrics lack %q:\n%s", want, body)
		}
	}
}
