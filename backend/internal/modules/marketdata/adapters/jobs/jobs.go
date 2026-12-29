// Package jobs is the worker entry point of market data: the handlers of FetchMarketOrders and
// FetchMarketHistory (contracts/messages). A payload is checked strictly against the contract; the
// use case then re-checks the subscription, so a payload for a deleted subscription does nothing.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

// Job types of the two collection jobs.
const (
	OrdersJobType  = "FetchMarketOrders"
	HistoryJobType = "FetchMarketHistory"
)

// Collector is what a handler needs from a collection use case.
type Collector interface {
	Collect(ctx context.Context, j application.FetchJob, correlation string) (application.CollectOutcome, error)
}

type payload struct {
	SubscriptionID *int64  `json:"subscription_id"`
	Region         *uint32 `json:"region_id"`
	Type           *uint32 `json:"type_id"`
}

func invalid(what string) error {
	return fault.New(fault.Validation, "malformed "+what+" payload")
}

func decode(raw []byte, what string) (application.FetchJob, error) {
	var p payload
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || p.SubscriptionID == nil || p.Region == nil || p.Type == nil {
		return application.FetchJob{}, invalid(what)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return application.FetchJob{}, invalid(what) // data after the object
	}
	return application.FetchJob{SubscriptionID: *p.SubscriptionID, Region: *p.Region, Type: *p.Type}, nil
}

func handler(c Collector, what string) jobs.Handler {
	return func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
		j, err := decode(env.Payload, what)
		if err != nil {
			return err
		}
		_, err = c.Collect(ctx, j, jc.CorrelationID)
		return err
	}
}

// OrdersRegistration registers FetchMarketOrders. A run pages through one region's orders for one
// type, so it gets the longest timeout; four run at once, inside the ESI client's own limits.
func OrdersRegistration(c Collector) jobs.Registration {
	return jobs.Registration{Type: OrdersJobType, Queue: jobs.MarketOrders, Min: 1, Current: 1, Handler: handler(c, OrdersJobType),
		Options: jobs.Options{Timeout: 120 * time.Second, Concurrency: 4}}
}

// HistoryRegistration registers FetchMarketHistory: one small request, run at most twice at once.
func HistoryRegistration(c Collector) jobs.Registration {
	return jobs.Registration{Type: HistoryJobType, Queue: jobs.MarketHistory, Min: 1, Current: 1, Handler: handler(c, HistoryJobType),
		Options: jobs.Options{Timeout: 60 * time.Second, Concurrency: 2}}
}
