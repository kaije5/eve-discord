// Package application holds the market-alert use cases: managing alerts, evaluating them against
// shared market data, and delivering the notifications of their crossings. It knows no SQL, HTTP,
// Discord or Redis; the adapters implement the ports in ports.go, and every other module is
// reached through a narrow interface defined here.
package application

import (
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// AlertID is the number users see and type. It is unique across users; ownership is checked on
// every use, and another user's id behaves exactly like a missing one.
type AlertID int64

// Status is the lifecycle of an alert, independent of its evaluation phase.
type Status uint8

const (
	Active Status = iota + 1
	Paused
	// Completed is a one-time alert after its first durable event.
	Completed
	// Deleted is soft: kept for the event history until retention, invisible to the user.
	Deleted
)

func (s Status) String() string {
	switch s {
	case Active:
		return "active"
	case Paused:
		return "paused"
	case Completed:
		return "completed"
	case Deleted:
		return "deleted"
	}
	return "invalid"
}

// ParseStatus reads the stored word.
func ParseStatus(s string) (Status, bool) {
	for _, v := range []Status{Active, Paused, Completed, Deleted} {
		if v.String() == s {
			return v, true
		}
	}
	return 0, false
}

// Spec is what a user asks for when creating an alert.
type Spec struct {
	Market    market.Market
	Scope     market.Scope
	Side      market.Side
	Threshold domain.Threshold
	Repeat    bool
}

// Alert is a stored alert with its evaluation state.
type Alert struct {
	ID         AlertID
	Owner      id.DiscordUser
	DemandKey  string
	Spec       Spec
	CooldownMs uint64
	Hysteresis domain.Decimal
	Status     Status
	State      domain.State
	// Version changes with every write of the state; evaluations are compare-and-set on it.
	Version         int64
	LastObservedAt  *clock.Millis
	LastEvaluatedAt *clock.Millis
	CreatedAt       clock.Millis
}

// HolderPrefix starts every holder key this module registers in the shared market demand.
const HolderPrefix = "market-alerts:"

// HolderKey is the demand holder of the alert with this demand key.
func HolderKey(demandKey string) string { return HolderPrefix + demandKey }

// Holder is the alert's demand holder.
func (a Alert) Holder() string { return HolderKey(a.DemandKey) }

// Disposition is what happens to a crossing's notification, decided when the crossing is recorded.
type Disposition string

const (
	DeliveryPending            Disposition = "pending"
	DeliverySuppressedCooldown Disposition = "suppressed_cooldown"
	DeliverySuppressedConsent  Disposition = "suppressed_no_consent"
	DeliverySuppressedBlocked  Disposition = "suppressed_blocked"
)

// Crossing is one durable alert event: the moment a condition was met (or met inside the
// cooldown), with the numbers that made it so. It is rendered from these numbers later, never
// from the market as it is then.
type Crossing struct {
	Alert     AlertID
	Owner     id.DiscordUser
	Triggered bool
	Price     money.Price
	Baseline  *money.Price
	// Deviation is the exact percentage text, empty without a baseline.
	Deviation  string
	ObservedAt clock.Millis
	Delivery   Disposition
	CreatedAt  clock.Millis
}

// Errors the use cases report to their callers.
var (
	// ErrNotFound is a missing alert, or one another user owns.
	ErrNotFound = errors.New("no such alert")
	// ErrContended means concurrent writers kept winning; the operation is safe to retry.
	ErrContended = errors.New("alert is being changed by another operation")
)

// LimitError means the owner already holds the most alerts allowed.
type LimitError struct{ Max uint32 }

func (e *LimitError) Error() string { return fmt.Sprintf("alert limit of %d reached", e.Max) }

// StateError means the alert is in a state the change does not apply to.
type StateError struct{ Status Status }

func (e *StateError) Error() string { return "alert is " + e.Status.String() }

// Permission is whether a user may be sent notifications now.
type Permission uint8

const (
	NoConsent Permission = iota + 1
	Allowed
	Blocked
)

// BlockReason says why Discord refused a user permanently.
type BlockReason uint8

const (
	BlockedByUser BlockReason = iota + 1
	AppUninstalled
	BlockedOther
)
