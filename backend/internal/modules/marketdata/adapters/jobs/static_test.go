package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type importer struct {
	calls int
	out   application.CatalogOutcome
	err   error
}

func (i *importer) Import(context.Context) (application.CatalogOutcome, error) {
	i.calls++
	return i.out, i.err
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func runSync(reg platform.Registration, payload string) error {
	env := job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)}
	return reg.Handler(context.Background(), platform.JobContext{CorrelationID: "corr-1"}, env)
}

func TestSyncStaticDataFollowsTheContractedQueueAndLimits(t *testing.T) {
	reg := jobs.SyncRegistration(&importer{}, quiet())
	if reg.Type != "SyncStaticData" || reg.Queue != platform.StaticData || reg.Min != 1 || reg.Current != 1 ||
		reg.Options.Concurrency != 1 || reg.Options.Timeout != 300*time.Second {
		t.Fatalf("registration %+v", reg)
	}
}

func TestSyncStaticDataRunsTheImportOnAnEmptyPayloadOnly(t *testing.T) {
	i := &importer{out: application.CatalogOutcome{Imported: true, Release: "R1", Types: 3}}
	if err := runSync(jobs.SyncRegistration(i, quiet()), `{}`); err != nil || i.calls != 1 {
		t.Fatalf("err %v calls %d", err, i.calls)
	}
	for _, payload := range []string{``, `null`, `[]`, `{"x":1}`, `{} {}`, `{`, `1`} {
		i := &importer{}
		err := runSync(jobs.SyncRegistration(i, quiet()), payload)
		if fault.CategoryOf(err) != fault.Validation || i.calls != 0 {
			t.Errorf("%q: err %v calls %d", payload, err, i.calls)
		}
	}
}

// The frozen example of contracts/messages is what the Rust scheduler writes; the handler must take
// the envelope as it is.
func TestTheContractedExampleEnvelopeIsAccepted(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(cases.Root(t), "messages", "SyncStaticData", "v1.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var env job.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	i := &importer{}
	reg := jobs.SyncRegistration(i, quiet())
	if err := reg.Handler(context.Background(), platform.JobContext{CorrelationID: "c"}, env); err != nil || i.calls != 1 {
		t.Fatalf("err %v calls %d", err, i.calls)
	}
}

func TestAnUnchangedReleaseIsASuccess(t *testing.T) {
	if err := runSync(jobs.SyncRegistration(&importer{out: application.CatalogOutcome{Release: "R1"}}, quiet()), `{}`); err != nil {
		t.Fatal(err)
	}
}

func TestAnImportFailureIsReturnedUnchangedSoTheJobSystemClassifiesIt(t *testing.T) {
	for _, c := range fault.AllCategories() {
		boom := fault.New(c, "x")
		if err := runSync(jobs.SyncRegistration(&importer{err: boom}, quiet()), `{}`); !errors.Is(err, boom) {
			t.Errorf("%v: %v", c, err)
		}
	}
}

func schedule(t *testing.T, r *sched) (key, queue, jobType string, schema int, payload string, interval, next int64, enabled int) {
	t.Helper()
	if err := r.conn.QueryRow(context.Background(),
		`SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled FROM scheduled_jobs WHERE schedule_key = 'sde-sync'`).
		Scan(&key, &queue, &jobType, &schema, &payload, &interval, &next, &enabled); err != nil {
		t.Fatal(err)
	}
	return
}

func TestTheSyncScheduleIsDueAtOnceAndEveryStartMakesItDueAgainWithTheCurrentInterval(t *testing.T) {
	r := newSched(t)
	now := clock.Millis(1_800_000_000_000)
	if err := jobs.EnsureSyncSchedule(context.Background(), r.pool, now, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	key, queue, typ, schema, payload, interval, next, enabled := schedule(t, r)
	if key != "sde-sync" || queue != "jobs:static-data" || typ != "SyncStaticData" || schema != 1 || payload != "{}" ||
		interval != 86_400_000 || next != int64(now) || enabled != 1 {
		t.Fatalf("%s %s %s %d %s %d %d %d", key, queue, typ, schema, payload, interval, next, enabled)
	}
	// The reference rewrites the schedule at every start: due now, new interval.
	later := now + 5*60_000
	if err := jobs.EnsureSyncSchedule(context.Background(), r.pool, later, 6*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, interval, next, _ := schedule(t, r); interval != 6*3_600_000 || next != int64(later) {
		t.Fatalf("interval %d next %d", interval, next)
	}
	var n int
	if err := r.conn.QueryRow(context.Background(), `SELECT count(*) FROM scheduled_jobs WHERE schedule_key = 'sde-sync'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows %d %v", n, err)
	}
}

func TestADisabledSyncScheduleStaysDisabledLikeTheReference(t *testing.T) {
	r := newSched(t)
	now := clock.Millis(1_800_000_000_000)
	if err := jobs.EnsureSyncSchedule(context.Background(), r.pool, now, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := r.conn.Exec(context.Background(), `UPDATE scheduled_jobs SET enabled = 0 WHERE schedule_key = 'sde-sync'`); err != nil {
		t.Fatal(err)
	}
	if err := jobs.EnsureSyncSchedule(context.Background(), r.pool, now+1, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, _, _, enabled := schedule(t, r); enabled != 0 {
		t.Fatal("an operator's disable was undone at start")
	}
}
