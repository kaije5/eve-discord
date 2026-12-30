package application

import (
	"context"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// IDs makes the identifiers of jobs and demand keys (lowercase version 4 UUIDs).
type IDs interface{ New() string }

// ---- ports this module defines for the modules it consumes

// Demand is the shared market demand: a market is collected while some holder holds it. The
// market-data module's Demand satisfies it as it is.
type Demand interface {
	Hold(ctx context.Context, holder string, m market.Market) error
	Release(ctx context.Context, holder string) error
	ReplaceHolds(ctx context.Context, prefix string, holds []market.Hold) (skipped []string, err error)
}

// Prices is the shared market data. The market-data Reader satisfies it.
type Prices interface {
	Price(ctx context.Context, m market.Market, scope market.Scope, side market.Side) (market.Observation, error)
	Baseline(ctx context.Context, m market.Market, windowDays uint32) (*market.Baseline, error)
}

// Catalog names markets, items and stations. found=false is a miss, never an error.
type Catalog interface {
	ItemName(ctx context.Context, t id.Type) (name string, found bool, err error)
	RegionName(ctx context.Context, r id.Region) (name string, found bool, err error)
	Station(ctx context.Context, stationID uint64) (name string, region id.Region, found bool, err error)
}

// Policy is what accounts knows about a user's notifications.
type Policy interface {
	Permission(ctx context.Context, user id.DiscordUser) (Permission, error)
	// Block records a permanent delivery failure; a check older than the stored one changes
	// nothing, so a replay cannot override a newer test.
	Block(ctx context.Context, user id.DiscordUser, reason BlockReason, at clock.Millis) error
}

// Sink sends one private message. A failure is a *notify.Failure.
type Sink interface {
	SendDirect(ctx context.Context, user id.DiscordUser, msg notify.DirectMessage) error
}

// ---- storage ports

// NewAlert is an alert to insert.
type NewAlert struct {
	Owner      id.DiscordUser
	DemandKey  string
	Spec       Spec
	CooldownMs uint64
	// Max is the most alerts (active or paused) one owner may hold.
	Max uint32
	Now clock.Millis
	// Kick builds the evaluation job written in the same transaction, once the id is known, so a
	// condition that already holds triggers without waiting for the next snapshot.
	Kick func(AlertID) job.Envelope
}

// Change moves an alert of Owner from one of From to To.
type Change struct {
	Owner id.DiscordUser
	ID    AlertID
	From  []Status
	To    Status
	Now   clock.Millis
	// Kick builds the evaluation job written when the alert becomes active again, from the alert's
	// market and new version.
	Kick func(m market.Market, version int64) job.Envelope
	// PauseEvent, when not zero, is the notification event a pause button was pressed on. The
	// store checks that it is still the alert's newest sent trigger that offers the pause inside
	// the same transaction as the change, after it holds the alert's row.
	PauseEvent int64
}

// ChangeResult says what a Change did.
type ChangeResult struct {
	// Found is false when the owner has no such alert.
	Found bool
	// Before is the status the alert had.
	Before Status
	// Applied is false when Before is not one of From.
	Applied bool
	// Superseded is true when PauseEvent was no longer the newest sent trigger that offers the
	// pause; nothing was changed.
	Superseded bool
}

// EvaluationWrite is one evaluation's result: the alert's new state and, for a crossing, the
// event and its notification, all in one transaction.
type EvaluationWrite struct {
	ID              AlertID
	ExpectedVersion int64
	State           domain.State
	ObservedAt      clock.Millis
	// BaselineRevision is the revision of the baseline the evaluation used, nil without one.
	BaselineRevision *clock.Millis
	Now              clock.Millis
	// Crossing is nil when nothing is to be recorded.
	Crossing    *Crossing
	Correlation string
}

// WriteResult says what an EvaluationWrite did.
type WriteResult struct {
	// Written is false when the alert changed since it was read (or is no longer active); nothing
	// was written then.
	Written bool
	// Recorded is true when this write inserted the crossing; a repeated crossing is not.
	Recorded bool
}

// AlertStore persists alerts, their crossings and the evaluation jobs that go with them. Every
// method is one atomic operation; the store owns lock order and the retry of transactions the
// server aborts.
type AlertStore interface {
	// Create inserts an active alert unless the owner already holds Max, and writes the kick job.
	// created is false at the limit.
	Create(ctx context.Context, n NewAlert) (AlertID, bool, error)
	// Get is nil when there is no such alert, whatever its owner or status.
	Get(ctx context.Context, alertID AlertID) (*Alert, error)
	// ByOwner lists the owner's alerts that are not deleted, in id order.
	ByOwner(ctx context.Context, owner id.DiscordUser) ([]Alert, error)
	ActiveOnMarket(ctx context.Context, m market.Market) ([]Alert, error)
	AllActive(ctx context.Context) ([]Alert, error)
	CountActive(ctx context.Context, owner id.DiscordUser) (uint32, error)
	CountHeld(ctx context.Context, owner id.DiscordUser) (uint32, error)
	Change(ctx context.Context, c Change) (ChangeResult, error)
	// RecordUnusable notes that the snapshot at observedAt had no price in the alert's scope and
	// side, which proves the alert is not stalled. It never moves coverage backwards and does not
	// touch the version.
	RecordUnusable(ctx context.Context, alertID AlertID, observedAt clock.Millis) error
	WriteEvaluation(ctx context.Context, w EvaluationWrite) (WriteResult, error)
}

// PendingNotification is a notification due to be sent, with the alert it belongs to.
type PendingNotification struct {
	Crossing  Crossing
	Alert     Alert
	State     string
	LastError string
	UpdatedAt clock.Millis
}

// Finish is the recorded result of one send attempt.
type Finish struct {
	EventID int64
	Attempt uint32
	// State is the state the attempt ends in: sent, pending (retry), failed or blocking.
	State string
	// Code is the error code, empty after a success.
	Code string
	// StartedAt stamps the row, and any block, with the request start.
	StartedAt, Now clock.Millis
	// Due is when the next attempt may run, for State pending.
	Due         *clock.Millis
	Correlation string
}

// NotificationStore persists the delivery state of crossings.
type NotificationStore interface {
	// Load returns what is due for this attempt, nil when nothing is. It also settles a row left
	// in sending by a process that died: it becomes failed with the code "unconfirmed" and is never
	// sent again.
	Load(ctx context.Context, eventID int64, attempt uint32, now, staleBefore clock.Millis) (*PendingNotification, error)
	// Claim moves a pending row to state and counts one send attempt when state is "sending".
	// False means another worker holds it or the attempt is not the next one.
	Claim(ctx context.Context, eventID int64, attempt uint32, now clock.Millis, state string) (bool, error)
	// Finish records the result and, for a retry, queues the next attempt. outcome is the state
	// the row ended in; found is false when the owner was erased meanwhile.
	Finish(ctx context.Context, f Finish) (outcome string, found bool, err error)
	// FinishBlock settles a row after the recipient's block was recorded.
	FinishBlock(ctx context.Context, eventID int64) error
}

// EraseStore removes one user's alert data.
type EraseStore interface {
	// MarkOwnerDeleted marks every alert of the owner deleted (raising their versions, so an
	// evaluation in flight loses its guarded write) and returns all their demand keys.
	MarkOwnerDeleted(ctx context.Context, owner id.DiscordUser, now clock.Millis) ([]string, error)
	// DeleteOwner deletes the owner's notification records, crossings and alerts.
	DeleteOwner(ctx context.Context, owner id.DiscordUser) (uint64, error)
}

// Settings are the alert limits.
type Settings struct {
	Cooldown    time.Duration
	MaxPerUser  uint32
	PeriodsDays []uint32
	// DefaultRegion is the region a command uses when none is chosen.
	DefaultRegion id.Region
}
