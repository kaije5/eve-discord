package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type evaluator struct {
	markets []market.Market
	corr    []string
	err     error
}

func (e *evaluator) EvaluateMarket(_ context.Context, m market.Market, correlation string) (application.Report, error) {
	e.markets = append(e.markets, m)
	e.corr = append(e.corr, correlation)
	return application.Report{}, e.err
}

type deliverer struct {
	calls []application.SendJob
	corr  []string
	err   error
}

func (d *deliverer) Run(_ context.Context, correlation string, j application.SendJob) error {
	d.calls = append(d.calls, j)
	d.corr = append(d.corr, correlation)
	return d.err
}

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

func TestEveryTriggerEvaluatesTheMarketItNames(t *testing.T) {
	for typ, payload := range map[string]string{
		"EvaluateMarketAlerts":  `{"region_id":10000002,"type_id":34}`,
		"MarketSnapshotUpdated": `{"region_id":10000002,"type_id":34,"observed_at":1765000000000}`,
		"MarketBaselineUpdated": `{"region_id":10000002,"type_id":34,"utc_day":20800}`,
	} {
		ev := &evaluator{}
		regs := jobs.Registrations(ev, &deliverer{})
		if err := run(find(t, regs, typ), payload); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if len(ev.markets) != 1 || ev.markets[0] != (market.Market{Region: 10000002, Type: 34}) || ev.corr[0] != "corr-1" {
			t.Fatalf("%s: evaluated %+v with %v", typ, ev.markets, ev.corr)
		}
	}
}

func TestMalformedTriggerPayloadsNeverReachTheEvaluator(t *testing.T) {
	bad := map[string][]string{
		"EvaluateMarketAlerts": {``, `{}`, `{"region_id":1}`, `{"region_id":1,"type_id":2,"x":1}`, `{"region_id":-1,"type_id":2}`, `{"region_id":1,"type_id":4294967296}`},
		"MarketSnapshotUpdated": {`{"region_id":1,"type_id":2}`, `{"region_id":1,"type_id":2,"observed_at":-1}`, `{"region_id":1,"type_id":2,"observed_at":1,"x":1}`,
			`{"region_id":1,"type_id":2,"observed_at":1.5}`},
		"MarketBaselineUpdated": {`{"region_id":1,"type_id":2}`, `{"region_id":1,"type_id":2,"utc_day":2147483648}`, `{"region_id":1,"type_id":2,"utc_day":1,"x":1}`},
	}
	for typ, payloads := range bad {
		for _, p := range payloads {
			ev := &evaluator{}
			err := run(find(t, jobs.Registrations(ev, &deliverer{}), typ), p)
			if err == nil || fault.CategoryOf(err) != fault.Validation {
				t.Errorf("%s %q: err = %v", typ, p, err)
			}
			if len(ev.markets) != 0 {
				t.Errorf("%s %q: evaluated a market on a bad payload", typ, p)
			}
		}
	}
}

func TestAnEvaluationErrorIsReturnedUnchanged(t *testing.T) {
	boom := fault.New(fault.TransientInfra, "db down")
	ev := &evaluator{err: boom}
	err := run(find(t, jobs.Registrations(ev, &deliverer{}), "EvaluateMarketAlerts"), `{"region_id":1,"type_id":2}`)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestSendNotificationPassesTheEventAndAttemptToTheWorker(t *testing.T) {
	d := &deliverer{}
	if err := run(find(t, jobs.Registrations(&evaluator{}, d), "SendNotification"), `{"event_id":42,"attempt":2}`); err != nil {
		t.Fatal(err)
	}
	if len(d.calls) != 1 || d.calls[0] != (application.SendJob{EventID: 42, Attempt: 2}) || d.corr[0] != "corr-1" {
		t.Fatalf("calls = %+v", d.calls)
	}
}

func TestMalformedSendPayloadsNeverReachTheWorker(t *testing.T) {
	for _, p := range []string{``, `{}`, `{"event_id":1}`, `{"attempt":1}`, `{"event_id":1,"attempt":-1}`, `{"event_id":1,"attempt":1,"x":0}`, `{"event_id":"1","attempt":1}`} {
		d := &deliverer{}
		err := run(find(t, jobs.Registrations(&evaluator{}, d), "SendNotification"), p)
		if err == nil || fault.CategoryOf(err) != fault.Validation || len(d.calls) != 0 {
			t.Errorf("%q: err = %v calls = %d", p, err, len(d.calls))
		}
	}
}

func TestRegistrationsFollowTheContractedQueuesAndLimits(t *testing.T) {
	regs := jobs.Registrations(&evaluator{}, &deliverer{})
	if len(regs) != 4 {
		t.Fatalf("registrations = %d, want 4", len(regs))
	}
	for _, typ := range []string{"EvaluateMarketAlerts", "MarketSnapshotUpdated", "MarketBaselineUpdated"} {
		r := find(t, regs, typ)
		if r.Queue != platform.AlertsEvaluate || r.Min != 1 || r.Current != 1 || r.Options.Concurrency != 4 || r.Options.Timeout != 60*time.Second {
			t.Errorf("%s registration = %+v", typ, r)
		}
	}
	s := find(t, regs, "SendNotification")
	// The attempt timeout equals the worker timeout, so a row still sending after it is a dead worker's.
	if s.Queue != platform.Notifications || s.Options.Concurrency != 2 || s.Options.MaxAttempts != 4 || s.Options.Timeout != application.WorkerTimeout {
		t.Errorf("send registration = %+v", s)
	}
}
