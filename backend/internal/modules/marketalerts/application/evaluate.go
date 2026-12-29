package application

import (
	"context"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// maxEvaluationAttempts is how many version conflicts one alert tolerates before the job is
// retried.
const maxEvaluationAttempts = 5

// Report counts what one evaluation of a market did.
type Report struct {
	Evaluated, Triggered, Suppressed int
	// Skipped alerts were left untouched: data missing, stale or older than what they have seen.
	Skipped int
}

type outcome uint8

const (
	outcomeTriggered outcome = iota + 1
	outcomeSuppressed
	outcomeUnchanged
	outcomeSkipped
)

// Evaluator evaluates the active alerts of one market against the current shared data. Every
// market event is only a trigger: the evaluator always reads the latest snapshot and baseline, so
// duplicate, late or reordered events cannot move an alert backwards. An observation older than
// the newest one an alert has seen is rejected, the state write is a compare-and-set on the
// alert's version, and the crossing's key derives from that version, so two workers can never
// record the same crossing twice.
type Evaluator struct {
	store  AlertStore
	prices Prices
	policy Policy
	sync   *DemandSync
	clk    clock.Clock
	log    *slog.Logger
}

// NewEvaluator returns an evaluator.
func NewEvaluator(store AlertStore, prices Prices, policy Policy, sync *DemandSync, clk clock.Clock, log *slog.Logger) *Evaluator {
	if log == nil {
		log = slog.Default()
	}
	return &Evaluator{store: store, prices: prices, policy: policy, sync: sync, clk: clk, log: log}
}

type priceKey struct {
	scope market.Scope
	side  market.Side
}

// EvaluateMarket evaluates every active alert on m. It is safe to repeat and to run concurrently.
// correlation is the job's correlation id and rides on the notifications it creates.
func (e *Evaluator) EvaluateMarket(ctx context.Context, m market.Market, correlation string) (Report, error) {
	alerts, err := e.store.ActiveOnMarket(ctx, m)
	if err != nil {
		return Report{}, err
	}
	prices := map[priceKey]market.Observation{}
	baselines := map[uint32]*market.Baseline{}
	var rep Report
	for _, alert := range alerts {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		key := priceKey{alert.Spec.Scope, alert.Spec.Side}
		obs, ok := prices[key]
		if !ok {
			if obs, err = e.prices.Price(ctx, m, key.scope, key.side); err != nil {
				return rep, err
			}
			prices[key] = obs
		}
		var baseline *market.Baseline
		if days, windowed := alert.Spec.Threshold.WindowDays(); windowed {
			if baseline, ok = baselines[days]; !ok {
				if baseline, err = e.prices.Baseline(ctx, m, days); err != nil {
					return rep, err
				}
				baselines[days] = baseline
			}
		}
		out, err := e.evaluateAlert(ctx, alert, obs, baseline, correlation)
		if err != nil {
			return rep, err
		}
		switch out {
		case outcomeTriggered:
			rep.Triggered++
		case outcomeSuppressed:
			rep.Suppressed++
		case outcomeSkipped:
			rep.Skipped++
		}
		if out != outcomeSkipped {
			rep.Evaluated++
		}
		e.log.Debug("alert evaluated", "alert", int64(alert.ID), "outcome", int(out), "correlation_id", correlation)
	}
	return rep, nil
}

func sameState(a, b domain.State) bool {
	if a.Phase != b.Phase || a.Completed != b.Completed || (a.LastTrigger == nil) != (b.LastTrigger == nil) {
		return false
	}
	return a.LastTrigger == nil || *a.LastTrigger == *b.LastTrigger
}

func (e *Evaluator) evaluateAlert(ctx context.Context, alert Alert, obs market.Observation, baseline *market.Baseline, correlation string) (outcome, error) {
	for range maxEvaluationAttempts {
		// Stale or missing data never triggers and never re-arms.
		if obs.Freshness.Kind != market.Fresh || obs.ObservedAt == nil {
			return outcomeSkipped, nil
		}
		observedAt := *obs.ObservedAt
		if obs.Price == nil {
			// A fresh snapshot without a price in this scope is normal. Record that it was handled
			// so monitoring does not read the alert as stalled.
			return outcomeSkipped, e.store.RecordUnusable(ctx, alert.ID, observedAt)
		}
		var average *money.Price
		if baseline != nil {
			avg := baseline.Average
			average = &avg
		}
		if alert.LastObservedAt != nil && observedAt < *alert.LastObservedAt {
			return outcomeSkipped, nil
		}
		now := e.clk.Now()
		dom, err := domain.RestoreAlert(alert.Spec.Threshold, alert.Spec.Repeat, alert.CooldownMs, alert.Hysteresis, alert.State)
		if err != nil {
			return 0, fault.Wrap(fault.PermanentInfra, "a stored alert rule is invalid", err)
		}
		result := dom.Evaluate(obs.Price, average, now)
		if result == domain.Unavailable {
			return outcomeSkipped, nil
		}
		state := dom.State()
		// Even a no-op decision on a percentage alert must invalidate older in-flight reads: a new
		// baseline can leave the order timestamp unchanged. A price alert has nothing new to say.
		if average == nil && result == domain.Unchanged && sameState(state, alert.State) && alert.LastObservedAt != nil && *alert.LastObservedAt == observedAt {
			return outcomeUnchanged, nil
		}
		var crossing *Crossing
		switch result {
		case domain.Triggered:
			delivery, err := e.deliveryFor(ctx, alert)
			if err != nil {
				return 0, err
			}
			crossing = e.crossing(alert, true, *obs.Price, average, observedAt, delivery, now)
		case domain.Suppressed:
			crossing = e.crossing(alert, false, *obs.Price, average, observedAt, DeliverySuppressedCooldown, now)
		}
		var revision *clock.Millis
		if baseline != nil {
			rev := baseline.ComputedAt
			revision = &rev
		}
		res, err := e.store.WriteEvaluation(ctx, EvaluationWrite{ID: alert.ID, ExpectedVersion: alert.Version, State: state, ObservedAt: observedAt,
			BaselineRevision: revision, Now: now, Crossing: crossing, Correlation: correlation})
		if err != nil {
			return 0, err
		}
		if !res.Written {
			fresh, err := e.store.Get(ctx, alert.ID)
			if err != nil {
				return 0, err
			}
			if fresh == nil || fresh.Status != Active {
				// Paused, deleted or completed meanwhile: nothing to evaluate.
				return outcomeSkipped, nil
			}
			alert = *fresh
			if obs, err = e.prices.Price(ctx, alert.Spec.Market, alert.Spec.Scope, alert.Spec.Side); err != nil {
				return 0, err
			}
			baseline = nil
			if days, windowed := alert.Spec.Threshold.WindowDays(); windowed {
				if baseline, err = e.prices.Baseline(ctx, alert.Spec.Market, days); err != nil {
					return 0, err
				}
			}
			continue
		}
		if state.Completed {
			// A one-time alert is done: stop collecting for it.
			if err := e.sync.Sync(ctx, alert.ID); err != nil {
				return 0, err
			}
		}
		switch result {
		case domain.Triggered:
			return outcomeTriggered, nil
		case domain.Suppressed:
			return outcomeSuppressed, nil
		}
		return outcomeUnchanged, nil
	}
	return 0, fault.Wrap(fault.TransientInfra, "alert is being changed by another operation", ErrContended)
}

func (e *Evaluator) crossing(alert Alert, triggered bool, price money.Price, average *money.Price, observedAt clock.Millis, d Disposition, now clock.Millis) *Crossing {
	c := &Crossing{Alert: alert.ID, Owner: alert.Owner, Triggered: triggered, Price: price, Baseline: average, ObservedAt: observedAt, Delivery: d, CreatedAt: now}
	if average != nil {
		if dev, ok := domain.Deviation(price, *average); ok {
			c.Deviation = dev.String()
		}
	}
	return c
}

func (e *Evaluator) deliveryFor(ctx context.Context, alert Alert) (Disposition, error) {
	p, err := e.policy.Permission(ctx, alert.Owner)
	if err != nil {
		return "", err
	}
	switch p {
	case Allowed:
		return DeliveryPending, nil
	case Blocked:
		return DeliverySuppressedBlocked, nil
	}
	return DeliverySuppressedConsent, nil
}
