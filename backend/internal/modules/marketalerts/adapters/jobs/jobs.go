// Package jobs is the worker entry point of market alerts: the handlers of the three evaluation
// triggers (EvaluateMarketAlerts, MarketSnapshotUpdated, MarketBaselineUpdated) and of
// SendNotification (contracts/messages). All three triggers do the same thing: evaluate the alerts
// of one market against the data as it is now. The extra fields of a trigger are only checked, never
// trusted, so a duplicate, late or reordered trigger cannot move an alert backwards.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

// Evaluator is what the trigger handlers need from the evaluation use case.
type Evaluator interface {
	EvaluateMarket(ctx context.Context, m market.Market, correlation string) (application.Report, error)
}

// Deliverer is what the send handler needs from the delivery worker.
type Deliverer interface {
	Run(ctx context.Context, correlation string, j application.SendJob) error
}

func invalid(typ string) error { return fault.New(fault.Validation, "malformed "+typ+" payload") }

// strict decodes exactly one JSON object into v, rejecting unknown fields and trailing data.
func strict(raw []byte, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

type marketIDs struct {
	Region *uint32 `json:"region_id"`
	Type   *uint32 `json:"type_id"`
}

func (p marketIDs) market() (market.Market, bool) {
	if p.Region == nil || p.Type == nil {
		return market.Market{}, false
	}
	return market.Market{Region: id.Region(*p.Region), Type: id.Type(*p.Type)}, true
}

type evaluatePayload struct{ marketIDs }

type snapshotPayload struct {
	marketIDs
	ObservedAt *uint64 `json:"observed_at"`
}

type baselinePayload struct {
	marketIDs
	UTCDay *int32 `json:"utc_day"`
}

// The readers of a trigger payload return the market it names and whether the payload is valid.
func readEvaluate(raw []byte) (market.Market, bool) {
	var p evaluatePayload
	if !strict(raw, &p) {
		return market.Market{}, false
	}
	return p.market()
}

func readSnapshot(raw []byte) (market.Market, bool) {
	var p snapshotPayload
	if !strict(raw, &p) || p.ObservedAt == nil || *p.ObservedAt > 1<<53-1 {
		return market.Market{}, false
	}
	return p.market()
}

func readBaseline(raw []byte) (market.Market, bool) {
	var p baselinePayload
	if !strict(raw, &p) || p.UTCDay == nil {
		return market.Market{}, false
	}
	return p.market()
}

func trigger(typ string, ev Evaluator, read func([]byte) (market.Market, bool)) jobs.Registration {
	return jobs.Registration{
		Type: typ, Queue: jobs.AlertsEvaluate, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: 60 * time.Second, Concurrency: 4},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			m, ok := read(env.Payload)
			if !ok {
				return invalid(typ)
			}
			_, err := ev.EvaluateMarket(ctx, m, jc.CorrelationID)
			return err
		},
	}
}

type sendPayload struct {
	EventID *int64  `json:"event_id"`
	Attempt *uint32 `json:"attempt"`
}

func send(d Deliverer) jobs.Registration {
	return jobs.Registration{
		Type: application.SendJobType, Queue: jobs.Notifications, Min: 1, Current: 1,
		// The attempt must end before a row left in "sending" counts as a dead worker's.
		Options: jobs.Options{Timeout: application.WorkerTimeout, MaxAttempts: application.MaxSends, Concurrency: 2},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			var p sendPayload
			if !strict(env.Payload, &p) || p.EventID == nil || p.Attempt == nil {
				return invalid(application.SendJobType)
			}
			return d.Run(ctx, jc.CorrelationID, application.SendJob{EventID: *p.EventID, Attempt: *p.Attempt})
		},
	}
}

// Registrations are the four job types of the module.
func Registrations(ev Evaluator, d Deliverer) []jobs.Registration {
	return []jobs.Registration{
		trigger(application.EvaluateJobType, ev, readEvaluate),
		trigger(market.SnapshotUpdatedType, ev, readSnapshot),
		trigger(market.BaselineUpdatedType, ev, readBaseline),
		send(d),
	}
}
