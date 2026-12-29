package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type runner struct {
	calls int
	rep   application.ReminderReport
	err   error
}

func (r *runner) RunOnce(context.Context) (application.ReminderReport, error) {
	r.calls++
	return r.rep, r.err
}

type repairer struct {
	calls int
	err   error
}

func (r *repairer) RepairAll(context.Context) error {
	r.calls++
	return r.err
}

func run(reg platform.Registration, payload string) error {
	env := job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)}
	return reg.Handler(context.Background(), platform.JobContext{CorrelationID: "corr-1"}, env)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTheTickIsRegisteredOnTheMaintenanceQueueOneAtATime(t *testing.T) {
	reg := jobs.Registration(&runner{}, nil, quiet())
	if reg.Type != "ContractsReminderTick" || reg.Queue != platform.Maintenance || reg.Min != 1 || reg.Current != 1 {
		t.Fatalf("%+v", reg)
	}
	if reg.Options.Concurrency != 1 || reg.Options.Timeout != 120*time.Second {
		t.Fatalf("options %+v", reg.Options)
	}
	if jobs.ScheduleKey != "contracts-reminders" || jobs.Interval != 5*time.Minute {
		t.Fatal("schedule constants")
	}
}

func TestATickRunsTheRemindersAndRepairsDemand(t *testing.T) {
	r, d := &runner{rep: application.ReminderReport{Sent: 1}}, &repairer{}
	if err := run(jobs.Registration(r, d, quiet()), `{}`); err != nil || r.calls != 1 || d.calls != 1 {
		t.Fatalf("%v reminders=%d repairs=%d", err, r.calls, d.calls)
	}
}

func TestATickWithoutARepairerStillRunsTheReminders(t *testing.T) {
	r := &runner{}
	if err := run(jobs.Registration(r, nil, quiet()), `{}`); err != nil || r.calls != 1 {
		t.Fatalf("%v %d", err, r.calls)
	}
}

func TestAMalformedPayloadIsRejectedWithoutRunning(t *testing.T) {
	for _, payload := range []string{``, `null`, `[]`, `{"x":1}`, `{} {}`, `{`, `1`} {
		r, d := &runner{}, &repairer{}
		err := run(jobs.Registration(r, d, quiet()), payload)
		if fault.CategoryOf(err) != fault.Validation || r.calls != 0 || d.calls != 0 {
			t.Errorf("%q: %v calls=%d/%d", payload, err, r.calls, d.calls)
		}
	}
}

func TestARunnerFailureFailsTheJobButDemandIsStillRepaired(t *testing.T) {
	r, d := &runner{err: fault.New(fault.TransientInfra, "storage")}, &repairer{}
	err := run(jobs.Registration(r, d, quiet()), `{}`)
	if !errors.Is(err, r.err) || d.calls != 1 {
		t.Fatalf("%v repairs=%d", err, d.calls)
	}
}

func TestARepairFailureFailsTheJobSoItIsRetried(t *testing.T) {
	r, d := &runner{}, &repairer{err: errors.New("demand down")}
	err := run(jobs.Registration(r, d, quiet()), `{}`)
	if fault.CategoryOf(err) != fault.TransientInfra || r.calls != 1 {
		t.Fatalf("%v", err)
	}
	d.err = context.Canceled
	if err := run(jobs.Registration(r, d, quiet()), `{}`); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancellation must stay itself: %v", err)
	}
}
