package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/jobs"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type collector struct {
	calls []application.FetchJob
	corr  []string
	out   application.CollectOutcome
	err   error
}

func (c *collector) Collect(_ context.Context, j application.FetchJob, correlation string) (application.CollectOutcome, error) {
	c.calls = append(c.calls, j)
	c.corr = append(c.corr, correlation)
	return c.out, c.err
}

func run(t *testing.T, reg platform.Registration, payload string) error {
	t.Helper()
	env := job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)}
	return reg.Handler(context.Background(), platform.JobContext{CorrelationID: "corr-1"}, env)
}

func TestOrdersJobPassesTheMarketAndTheCorrelationToTheCollector(t *testing.T) {
	c := &collector{out: application.Stored}
	if err := run(t, jobs.OrdersRegistration(c), `{"subscription_id":7,"region_id":10000002,"type_id":34}`); err != nil {
		t.Fatal(err)
	}
	if len(c.calls) != 1 || c.calls[0] != (application.FetchJob{SubscriptionID: 7, Region: 10000002, Type: 34}) || c.corr[0] != "corr-1" {
		t.Fatalf("calls = %+v corr = %v", c.calls, c.corr)
	}
}

func TestHistoryJobPassesTheMarketToTheCollector(t *testing.T) {
	c := &collector{out: application.NotModified}
	if err := run(t, jobs.HistoryRegistration(c), `{"subscription_id":7,"region_id":10000002,"type_id":34}`); err != nil {
		t.Fatal(err)
	}
	if len(c.calls) != 1 {
		t.Fatalf("calls = %+v", c.calls)
	}
}

func TestMalformedPayloadsAreValidationFaultsAndNeverReachTheCollector(t *testing.T) {
	payloads := map[string]string{
		"empty":              ``,
		"not an object":      `[1,2,3]`,
		"missing region":     `{"subscription_id":7,"type_id":34}`,
		"missing type":       `{"subscription_id":7,"region_id":10000002}`,
		"missing sub":        `{"region_id":10000002,"type_id":34}`,
		"unknown field":      `{"subscription_id":7,"region_id":10000002,"type_id":34,"extra":1}`,
		"negative region":    `{"subscription_id":7,"region_id":-1,"type_id":34}`,
		"region over 32 bit": `{"subscription_id":7,"region_id":4294967296,"type_id":34}`,
		"float id":           `{"subscription_id":7,"region_id":1.5,"type_id":34}`,
		"trailing data":      `{"subscription_id":7,"region_id":1,"type_id":34} {}`,
	}
	for _, history := range []bool{false, true} {
		for name, payload := range payloads {
			c := &collector{}
			reg := jobs.OrdersRegistration(c)
			if history {
				reg = jobs.HistoryRegistration(c)
			}
			err := run(t, reg, payload)
			if err == nil || fault.CategoryOf(err) != fault.Validation {
				t.Errorf("%s/%s: err = %v category %v", reg.Type, name, err, fault.CategoryOf(err))
			}
			if len(c.calls) != 0 {
				t.Errorf("%s/%s: the collector ran on a malformed payload", reg.Type, name)
			}
		}
	}
}

func TestACollectorErrorIsReturnedUnchangedSoTheJobSystemClassifiesIt(t *testing.T) {
	boom := fault.New(fault.RateLimited, "slow down")
	c := &collector{err: boom}
	err := run(t, jobs.OrdersRegistration(c), `{"subscription_id":1,"region_id":1,"type_id":1}`)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestRegistrationsFollowTheContractedQueuesAndLimits(t *testing.T) {
	o, h := jobs.OrdersRegistration(&collector{}), jobs.HistoryRegistration(&collector{})
	if o.Type != "FetchMarketOrders" || o.Queue != platform.MarketOrders || o.Min != 1 || o.Current != 1 || o.Options.Concurrency != 4 || o.Options.Timeout != 120*time.Second {
		t.Fatalf("orders registration = %+v", o)
	}
	if h.Type != "FetchMarketHistory" || h.Queue != platform.MarketHistory || h.Min != 1 || h.Current != 1 || h.Options.Concurrency != 2 || h.Options.Timeout != 60*time.Second {
		t.Fatalf("history registration = %+v", h)
	}
}
