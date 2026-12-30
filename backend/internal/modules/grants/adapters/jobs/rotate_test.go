package jobs_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type fakeMaintainer struct {
	runs int
	err  error
}

func (f *fakeMaintainer) Run(context.Context) (application.RotationReport, error) {
	f.runs++
	return application.RotationReport{}, f.err
}

func TestTheRotationJobRunsTheMaintenanceOnAnEmptyPayloadOnly(t *testing.T) {
	m := &fakeMaintainer{}
	reg := jobs.RotateRegistration(m)
	if reg.Type != "grants.rotate_keys" || reg.Queue != platform.Maintenance || reg.Options.Concurrency != 1 {
		t.Fatalf("%+v", reg)
	}
	for _, bad := range []string{`null`, `[]`, `{"x":1}`, ``, `{} {}`} {
		if err := reg.Handler(context.Background(), platform.JobContext{}, envelope(bad)); fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("payload %q: %v", bad, err)
		}
	}
	if m.runs != 0 {
		t.Fatal("a malformed payload ran the maintenance")
	}
	if err := reg.Handler(context.Background(), platform.JobContext{}, envelope(`{}`)); err != nil || m.runs != 1 {
		t.Fatalf("%v %d", err, m.runs)
	}
}

func TestAFailedMaintenanceIsATransientFailureThatCarriesNoCause(t *testing.T) {
	m := &fakeMaintainer{err: errors.New("pq: password=hunter2 refresh-token-text")}
	err := jobs.RotateRegistration(m).Handler(context.Background(), platform.JobContext{}, envelope(`{}`))
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	if msg := err.Error(); msg == "" || contains(msg, "hunter2") || contains(msg, "refresh-token") {
		t.Fatalf("the cause leaked into the job error: %q", msg)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
