// Package monitoring holds the work-verification vocabulary and the pure assessment rules of the
// sampler (ADR 0026). Modules report bounded aggregate evidence through the provider ports;
// Assess turns evidence into a status with fixed reason codes. Nothing here reads a clock, a
// database or the network: the caller passes now, so every rule is testable at exact boundaries.
//
// Boundary rule: a limit is exceeded only when the age is strictly greater than it. An age equal
// to a limit keeps the lower status.
package monitoring

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// MaxSampleAge is how old evidence or a sample may be before it reads as unknown, never healthy.
const MaxSampleAge = 120 * time.Second

// Status is the health of one component or of the whole system.
type Status string

const (
	Healthy  Status = "healthy"
	Idle     Status = "idle"
	Degraded Status = "degraded"
	Failing  Status = "failing"
	Unknown  Status = "unknown"
)

// Statuses lists every status in declaration order.
var Statuses = []Status{Healthy, Idle, Degraded, Failing, Unknown}

// Stage is one step of the alert pipeline.
type Stage string

const (
	Collection Stage = "collection"
	Evaluation Stage = "evaluation"
	Delivery   Stage = "delivery"
)

// Stages lists the stages in pipeline order, which is also the order of an assessment.
var Stages = []Stage{Collection, Evaluation, Delivery}

// PlatformComponent is the component name of the platform checks.
const PlatformComponent = "platform"

// Reason is a fixed, low-cardinality reason. The string form is part of the read API, the stored
// history and the metric labels.
type Reason string

// The declaration order is the sort order of reasons in an assessment (the reference sorts by it).
const (
	MarketStale            Reason = "market_stale"
	MarketMissing          Reason = "market_missing"
	AlertPending           Reason = "alert_pending"
	AlertWaitingInputs     Reason = "alert_waiting_inputs"
	AlertBaselineOutdated  Reason = "alert_baseline_outdated"
	AlertDemandMissing     Reason = "alert_demand_missing"
	DeliveryFailed         Reason = "delivery_failed"
	DeliveryUnconfirmed    Reason = "delivery_unconfirmed"
	DeliveryRetryScheduled Reason = "delivery_retry_scheduled"
	DeliveryInFlight       Reason = "delivery_in_flight"
	DeliveryRowMissing     Reason = "delivery_row_missing"
	DeliveryOverdue        Reason = "delivery_overdue"
	DeliveryStuckSending   Reason = "delivery_stuck_sending"
	DeliveryBlockedAccount Reason = "delivery_blocked_account"
	DependencyUnavailable  Reason = "dependency_unavailable"
	PlatformWorkOverdue    Reason = "platform_work_overdue"
	EvidenceMissing        Reason = "evidence_missing"
	EvidenceStale          Reason = "evidence_stale"
	EvidenceInconsistent   Reason = "evidence_inconsistent"
)

var reasonOrder = []Reason{MarketStale, MarketMissing, AlertPending, AlertWaitingInputs, AlertBaselineOutdated, AlertDemandMissing,
	DeliveryFailed, DeliveryUnconfirmed, DeliveryRetryScheduled, DeliveryInFlight, DeliveryRowMissing, DeliveryOverdue,
	DeliveryStuckSending, DeliveryBlockedAccount, DependencyUnavailable, PlatformWorkOverdue, EvidenceMissing, EvidenceStale, EvidenceInconsistent}

// Valid reports whether r is one of the fixed reasons.
func (r Reason) Valid() bool { return r.rank() >= 0 }

// Rank is the reason's position in declaration order, the number due-unit identities hash.
func (r Reason) Rank() int { return r.rank() }

func (r Reason) rank() int {
	for i, v := range reasonOrder {
		if v == r {
			return i
		}
	}
	return -1
}

// IsWaiting marks reasons that are reported but never overdue by themselves: the broken
// prerequisite shows up in the stage that owns it (for example a stale market in collection).
func (r Reason) IsWaiting() bool {
	return r == AlertWaitingInputs || r == DeliveryRetryScheduled || r == DeliveryInFlight
}

// Outcome is how a delivery ended, counted once per event over a trailing window. A recipient
// rejection is the user's setting, not a Discord outage, and never changes the stage status.
type Outcome string

const (
	Sent        Outcome = "sent"
	Cancelled   Outcome = "cancelled"
	Suppressed  Outcome = "suppressed"
	Failed      Outcome = "failed"
	Rejected    Outcome = "rejected"
	Unconfirmed Outcome = "unconfirmed"
)

var outcomeOrder = []Outcome{Sent, Cancelled, Suppressed, Failed, Rejected, Unconfirmed}

// Valid reports whether o is one of the fixed outcomes.
func (o Outcome) Valid() bool { return o.rank() >= 0 }

func (o Outcome) rank() int {
	for i, v := range outcomeOrder {
		if v == o {
			return i
		}
	}
	return -1
}

// Dependency is a platform dependency. The database keeps the wire name "sqlite" so stored
// history, the API and the dependency label stay continuous across the storage change.
type Dependency string

const (
	Database Dependency = "sqlite"
	Redis    Dependency = "redis"
	Gateway  Dependency = "gateway"
)

// StageEvidence is aggregate evidence for one stage. Identifiers never leave the owning adapter.
//
// Partition invariant: Expected == Current + sum(Outstanding). Each unit is counted once.
type StageEvidence struct {
	// ObservedAt is the shared cutoff used to read this evidence.
	ObservedAt clock.Millis
	Expected   uint64
	// Current counts the units whose inputs are accounted for (fresh, evaluated, delivered).
	Current     uint64
	Outstanding map[Reason]uint64
	// OldestDueSince is when the oldest non-waiting outstanding unit fell due, measured from the
	// start of the obligation, never reset by newer input. Set exactly when such a unit exists.
	OldestDueSince *clock.Millis
	LastSuccess    *clock.Millis
	// Outcomes recorded in the trailing window; empty for stages without terminal outcomes.
	Outcomes map[Outcome]uint64
	// DueUnits names each unit of due work (see DueUnitID) and when it fell due, for stages whose
	// provider cannot see how long a unit has really been waiting. Empty when OldestDueSince is
	// already exact. The sampler carries a unit's earlier due time forward only while the same
	// unit stays due.
	DueUnits map[uint64]clock.Millis
	// Crossings recorded in the trailing window, by creation time; only delivery sets it.
	Crossings *uint64
}

// DependencyCheck is one dependency probe. Available is nil when the check timed out or could not
// run.
type DependencyCheck struct {
	Dependency Dependency
	Available  *bool
	Required   bool
}

// PlatformEvidence is what the composition root can see of the platform.
type PlatformEvidence struct {
	ObservedAt   clock.Millis
	Dependencies []DependencyCheck
	// OldestDueSince is when the oldest due outbox row or job fell due; future schedules and
	// retries are excluded.
	OldestDueSince *clock.Millis
	LastESISuccess *clock.Millis
}

// StageProvider supplies one stage's evidence. cutoff is the shared sampling instant. A provider
// reads and sends nothing else: it may not write or call an upstream.
type StageProvider interface {
	Stage() Stage
	Collect(ctx context.Context, cutoff clock.Millis) (StageEvidence, error)
}

// PlatformProvider supplies the platform evidence.
type PlatformProvider interface {
	Collect(ctx context.Context, cutoff clock.Millis) (PlatformEvidence, error)
}

// Limits are the age limits of one stage. Warn maps to degraded, Fail to failing; nil is no limit.
type Limits struct{ Warn, Fail *time.Duration }

// Thresholds are the limits of every stage and of the platform.
type Thresholds struct{ Collection, Evaluation, Delivery, Platform Limits }

func dur(d time.Duration) *time.Duration { return &d }

// NewThresholds returns the specification's defaults. Collection derives from the market
// configuration: warn after two refresh intervals, fail past the freshness limit.
func NewThresholds(ordersRefresh, freshnessLimit time.Duration) Thresholds {
	return Thresholds{
		Collection: Limits{Warn: dur(2 * ordersRefresh), Fail: dur(freshnessLimit)},
		Evaluation: Limits{Fail: dur(120 * time.Second)},
		Delivery:   Limits{Fail: dur(300 * time.Second)},
		Platform:   Limits{Warn: dur(600 * time.Second)},
	}
}

// StageAssessment is the verdict on one stage.
type StageAssessment struct {
	Stage            Stage
	Status           Status
	Reasons          []Reason
	Expected         *uint64
	Current          *uint64
	Outstanding      map[Reason]uint64
	OldestDueAgeSecs *uint64
	LastSuccess      *clock.Millis
	Outcomes         map[Outcome]uint64
	ObservedAt       *clock.Millis
	// DueUnits are kept so the next sample can tell which work is still the same. Never shown by
	// a read API.
	DueUnits  map[uint64]clock.Millis
	Crossings *uint64
}

// PlatformAssessment is the verdict on the platform checks.
type PlatformAssessment struct {
	Status           Status
	Reasons          []Reason
	Dependencies     []DependencyCheck
	OldestDueAgeSecs *uint64
	LastESISuccess   *clock.Millis
	ObservedAt       *clock.Millis
}

// Assessment is one sample's verdict.
type Assessment struct {
	CheckedAt clock.Millis
	Status    Status
	Reasons   []Reason
	Stages    []StageAssessment
	Platform  PlatformAssessment
}

// Evidence is what one sample collected. A nil member means the provider failed or timed out.
type Evidence struct {
	Collection, Evaluation, Delivery *StageEvidence
	Platform                         *PlatformEvidence
}
