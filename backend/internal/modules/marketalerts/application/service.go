package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

// EvaluateJobType is the contracted job that asks for the alerts of one market to be evaluated.
const EvaluateJobType = "EvaluateMarketAlerts"

// evaluatePayload is the payload of EvaluateMarketAlerts (contracts/messages).
type evaluatePayload struct {
	Region uint32 `json:"region_id"`
	Type   uint32 `json:"type_id"`
}

// EvaluateJob is the decoded payload of an EvaluateMarketAlerts job.
type EvaluateJob = evaluatePayload

// Market is the market the job names.
func (p evaluatePayload) Market() market.Market {
	return market.Market{Region: id.Region(p.Region), Type: id.Type(p.Type)}
}

// ServiceDeps are the ports the alert service uses.
type ServiceDeps struct {
	Store   AlertStore
	Demand  Demand
	Sync    *DemandSync
	Catalog Catalog
	Clock   clock.Clock
	IDs     IDs
	// The rest serve the Discord commands (console.go); a service built without them still
	// creates, lists and changes alerts.
	Prices  Prices
	Policy  Policy
	Search  Search
	Actions ActionStore
}

// Service is the alert management use cases: create, list, pause, resume and delete. Every call is
// scoped to the calling Discord user; another user's alert id behaves exactly like a missing one.
type Service struct {
	d ServiceDeps
	s Settings
}

// NewService returns the service.
func NewService(d ServiceDeps, s Settings) *Service { return &Service{d: d, s: s} }

// firstStructureID: location ids from here up are player structures, which are not in the static
// data.
const firstStructureID = 1_000_000_000_000

// changedAlert is the refusal of a button whose notification is no longer the alert's newest.
const changedAlert = "This alert has changed. Run /eve-list-alerts to review it."

func invalid(msg string) error { return fault.New(fault.Validation, msg) }

func (s *Service) validate(ctx context.Context, spec Spec) error {
	if days, windowed := spec.Threshold.WindowDays(); windowed && !slices.Contains(s.s.PeriodsDays, days) {
		parts := make([]string, len(s.s.PeriodsDays))
		for i, d := range s.s.PeriodsDays {
			parts[i] = fmt.Sprintf("%dd", d)
		}
		return invalid("Choose one of the supported periods: " + strings.Join(parts, ", ") + ".")
	}
	if _, found, err := s.d.Catalog.ItemName(ctx, spec.Market.Type); err != nil {
		return err
	} else if !found {
		return invalid("Unknown item. Pick one from the suggestions.")
	}
	if _, found, err := s.d.Catalog.RegionName(ctx, spec.Market.Region); err != nil {
		return err
	} else if !found {
		return invalid("Unknown region. Pick one from the suggestions.")
	}
	if loc, ok := spec.Scope.LocationID(); ok {
		if loc == 0 {
			return invalid("Unknown station.")
		}
		if loc < firstStructureID {
			_, region, found, err := s.d.Catalog.Station(ctx, loc)
			switch {
			case err != nil:
				return err
			case !found:
				return invalid("Unknown station. Pick one from the suggestions.")
			case region != spec.Market.Region:
				return invalid("That station is not in the chosen region.")
			}
		}
	}
	return nil
}

func (s *Service) evaluationJob(m market.Market, key string, now clock.Millis) job.Envelope {
	payload, _ := json.Marshal(evaluatePayload{Region: uint32(m.Region), Type: uint32(m.Type)}) // plain struct: cannot fail
	return job.Envelope{JobID: s.d.IDs.New(), JobType: EvaluateJobType, SchemaVersion: 1, CreatedAt: int64(now), ScheduledFor: int64(now),
		CorrelationID: s.d.IDs.New(), IdempotencyKey: key, Payload: payload}
}

// Create creates an active alert, holds its market and queues a first evaluation, so a condition
// that already holds triggers once (ADR 0010).
func (s *Service) Create(ctx context.Context, owner id.DiscordUser, spec Spec) (AlertID, error) {
	if err := s.validate(ctx, spec); err != nil {
		return 0, err
	}
	held, err := s.d.Store.CountHeld(ctx, owner)
	if err != nil {
		return 0, err
	}
	if held >= s.s.MaxPerUser {
		return 0, &LimitError{Max: s.s.MaxPerUser}
	}
	demandKey := strings.ReplaceAll(s.d.IDs.New(), "-", "")
	holder := HolderKey(demandKey)
	// Hold first: it validates the market, and a hold without an alert is removed at the next
	// start, while an alert without a hold would not be collected.
	if err := s.d.Demand.Hold(ctx, holder, spec.Market); err != nil {
		if fault.CategoryOf(err) == fault.Validation {
			return 0, invalid("That item or region cannot be watched. Pick both from the suggestions.")
		}
		return 0, err
	}
	now := s.d.Clock.Now()
	created, ok, err := s.d.Store.Create(ctx, NewAlert{Owner: owner, DemandKey: demandKey, Spec: spec, CooldownMs: uint64(s.s.Cooldown.Milliseconds()),
		Max: s.s.MaxPerUser, Now: now, Kick: func(a AlertID) job.Envelope {
			return s.evaluationJob(spec.Market, fmt.Sprintf("alert-created:%d", a), now)
		}})
	if err != nil || !ok {
		s.releaseQuietly(ctx, holder)
		if err == nil {
			err = &LimitError{Max: s.s.MaxPerUser}
		}
		return 0, err
	}
	return created, nil
}

func (s *Service) releaseQuietly(ctx context.Context, holder string) {
	if err := s.d.Demand.Release(context.WithoutCancel(ctx), holder); err != nil {
		slog.Warn("releasing an unused market hold failed; the start-up reconcile removes it", "category", fault.CategoryOf(err).String())
	}
}

// List is the owner's alerts that are not deleted, in id order.
func (s *Service) List(ctx context.Context, owner id.DiscordUser) ([]Alert, error) {
	return s.d.Store.ByOwner(ctx, owner)
}

// ActiveCount is the owner's active alerts.
func (s *Service) ActiveCount(ctx context.Context, owner id.DiscordUser) (uint32, error) {
	return s.d.Store.CountActive(ctx, owner)
}

func (s *Service) change(ctx context.Context, owner id.DiscordUser, alertID AlertID, from []Status, to Status) error {
	return s.changeFrom(ctx, owner, alertID, from, to, 0)
}

// changeFrom is change for a button of the notification of pauseEvent (zero for a command).
func (s *Service) changeFrom(ctx context.Context, owner id.DiscordUser, alertID AlertID, from []Status, to Status, pauseEvent int64) error {
	now := s.d.Clock.Now()
	res, err := s.d.Store.Change(ctx, Change{Owner: owner, ID: alertID, From: from, To: to, Now: now, PauseEvent: pauseEvent, Kick: func(m market.Market, version int64) job.Envelope {
		return s.evaluationJob(m, fmt.Sprintf("alert-resumed:%d:%d", alertID, version), now)
	}})
	if err != nil {
		return err
	}
	switch {
	case !res.Found:
		return ErrNotFound
	case res.Superseded:
		return invalid(changedAlert)
	case res.Before == Active && to == Active:
		// A previous resume may have committed before its hold failed.
		return s.d.Sync.Sync(ctx, alertID)
	case !res.Applied:
		return &StateError{Status: res.Before}
	}
	return s.d.Sync.Sync(ctx, alertID)
}

// Pause stops evaluating an active alert and releases its market.
func (s *Service) Pause(ctx context.Context, owner id.DiscordUser, alertID AlertID) error {
	return s.change(ctx, owner, alertID, []Status{Active}, Paused)
}

// Resume re-activates a paused alert: it is re-armed and evaluated now.
func (s *Service) Resume(ctx context.Context, owner id.DiscordUser, alertID AlertID) error {
	return s.change(ctx, owner, alertID, []Status{Paused}, Active)
}

// Delete removes an alert from the user's configuration. Its events are kept until retention.
func (s *Service) Delete(ctx context.Context, owner id.DiscordUser, alertID AlertID) error {
	return s.change(ctx, owner, alertID, []Status{Active, Paused, Completed}, Deleted)
}
