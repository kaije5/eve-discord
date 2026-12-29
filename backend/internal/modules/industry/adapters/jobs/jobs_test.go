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
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type recipes struct {
	calls int
	err   error
}

func (r *recipes) RunOnce(context.Context) (application.RecipeOutcome, error) {
	r.calls++
	return application.RecipeOutcome{Kind: application.RecipesLoaded, Recipes: 3}, r.err
}

type costs struct {
	calls int
	err   error
}

func (c *costs) RunOnce(context.Context) (application.CostOutcome, error) {
	c.calls++
	return application.CostOutcome{Systems: 2, Prices: 5}, c.err
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func find(t *testing.T, regs []platform.Registration, typ string) platform.Registration {
	t.Helper()
	for _, r := range regs {
		if r.Type == typ {
			return r
		}
	}
	t.Fatalf("no registration for %s", typ)
	return platform.Registration{}
}

func run(reg platform.Registration, payload string) error {
	env := job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)}
	return reg.Handler(context.Background(), platform.JobContext{CorrelationID: "corr-1"}, env)
}

func TestBothJobsAreRegisteredOnTheMaintenanceQueueOneAtATime(t *testing.T) {
	regs := jobs.Registrations(&recipes{}, &costs{}, quiet())
	if len(regs) != 2 {
		t.Fatalf("%d registrations", len(regs))
	}
	for _, typ := range []string{"IndustryRecipeCheck", "IndustryCostRefresh"} {
		reg := find(t, regs, typ)
		if reg.Queue != platform.Maintenance || reg.Min != 1 || reg.Current != 1 {
			t.Errorf("%s: %+v", typ, reg)
		}
		if reg.Options.Concurrency != 1 || reg.Options.Timeout != 300*time.Second {
			t.Errorf("%s options %+v", typ, reg.Options)
		}
	}
}

func TestEachTickRunsItsOwnFeedOnly(t *testing.T) {
	r, c := &recipes{}, &costs{}
	regs := jobs.Registrations(r, c, quiet())
	if err := run(find(t, regs, "IndustryRecipeCheck"), `{}`); err != nil || r.calls != 1 || c.calls != 0 {
		t.Fatalf("recipe tick: %v recipes=%d costs=%d", err, r.calls, c.calls)
	}
	if err := run(find(t, regs, "IndustryCostRefresh"), `{}`); err != nil || r.calls != 1 || c.calls != 1 {
		t.Fatalf("cost tick: %v recipes=%d costs=%d", err, r.calls, c.calls)
	}
}

func TestASwitchedOffFeedAcceptsOldTicksAndDoesNothing(t *testing.T) {
	regs := jobs.Registrations(nil, nil, quiet())
	for _, typ := range []string{"IndustryRecipeCheck", "IndustryCostRefresh"} {
		if err := run(find(t, regs, typ), `{}`); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

func TestAMalformedPayloadIsRejectedWithoutRunning(t *testing.T) {
	for _, payload := range []string{``, `null`, `[]`, `{"x":1}`, `{} {}`, `{`, `1`} {
		r, c := &recipes{}, &costs{}
		regs := jobs.Registrations(r, c, quiet())
		for _, typ := range []string{"IndustryRecipeCheck", "IndustryCostRefresh"} {
			err := run(find(t, regs, typ), payload)
			if fault.CategoryOf(err) != fault.Validation {
				t.Errorf("%s %q: %v", typ, payload, err)
			}
		}
		if r.calls+c.calls != 0 {
			t.Errorf("%q ran a feed", payload)
		}
	}
}

func TestAFeedFailureFailsTheJobSoItIsRetried(t *testing.T) {
	boom := fault.New(fault.TransientInfra, "esi down")
	regs := jobs.Registrations(&recipes{err: boom}, &costs{err: boom}, quiet())
	for _, typ := range []string{"IndustryRecipeCheck", "IndustryCostRefresh"} {
		if err := run(find(t, regs, typ), `{}`); !errors.Is(err, boom) {
			t.Errorf("%s: %v", typ, err)
		}
	}
}
