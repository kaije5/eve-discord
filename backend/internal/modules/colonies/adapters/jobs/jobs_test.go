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
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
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

func run(reg platform.Registration, payload string) error {
	env := job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)}
	return reg.Handler(context.Background(), platform.JobContext{CorrelationID: "corr-1"}, env)
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTheTickIsRegisteredOnTheMaintenanceQueueOneAtATime(t *testing.T) {
	reg := jobs.Registration(&runner{}, quiet())
	if reg.Type != "ColoniesReminderTick" || reg.Queue != platform.Maintenance || reg.Min != 1 || reg.Current != 1 {
		t.Fatalf("%+v", reg)
	}
	if reg.Options.Concurrency != 1 || reg.Options.Timeout != 120*time.Second {
		t.Fatalf("options %+v", reg.Options)
	}
}

func TestATickRunsTheReminders(t *testing.T) {
	r := &runner{rep: application.ReminderReport{Sent: 1}}
	if err := run(jobs.Registration(r, quiet()), `{}`); err != nil || r.calls != 1 {
		t.Fatalf("%v calls=%d", err, r.calls)
	}
}

func TestAMalformedPayloadIsRejectedWithoutRunning(t *testing.T) {
	for _, payload := range []string{``, `null`, `[]`, `{"x":1}`, `{} {}`, `{`, `1`} {
		r := &runner{}
		err := run(jobs.Registration(r, quiet()), payload)
		if fault.CategoryOf(err) != fault.Validation || r.calls != 0 {
			t.Errorf("%q: %v calls=%d", payload, err, r.calls)
		}
	}
}

func TestARunnerFailureFailsTheJobSoItIsRetried(t *testing.T) {
	r := &runner{err: fault.New(fault.TransientInfra, "storage")}
	err := run(jobs.Registration(r, quiet()), `{}`)
	if !errors.Is(err, r.err) {
		t.Fatalf("%v", err)
	}
}
