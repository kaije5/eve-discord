// Package domain holds the contracts rules: whose point of view a contract is read from, what its
// status means now, when it is due and what its items are worth against order ladders (ADR 0031).
// It knows no ESI, SQL or HTTP types and reads no clock: time is an input. Nothing here moves
// goods or ISK, and nothing creates stock.
package domain

import (
	"math"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// Kind is the contract type this module understands. Auctions, loans and unknown types are never
// stored.
type Kind uint8

const (
	ItemExchange Kind = iota + 1
	Courier
)

func (k Kind) String() string {
	switch k {
	case ItemExchange:
		return "item_exchange"
	case Courier:
		return "courier"
	}
	return "invalid"
}

// ParseKind reads the stored text.
func ParseKind(s string) (Kind, bool) {
	switch s {
	case "item_exchange":
		return ItemExchange, true
	case "courier":
		return Courier, true
	}
	return 0, false
}

// Role is how the character relates to a contract. A contract the character merely sees is not
// one of these: ownership is never inferred from visibility.
type Role uint8

const (
	Issuer Role = iota + 1
	// Assignee: offered to the character, not yet accepted.
	Assignee
	Acceptor
)

func (r Role) String() string {
	switch r {
	case Issuer:
		return "issuer"
	case Assignee:
		return "assignee"
	case Acceptor:
		return "acceptor"
	}
	return "invalid"
}

// ParseRole reads the stored text.
func ParseRole(s string) (Role, bool) {
	switch s {
	case "issuer":
		return Issuer, true
	case "assignee":
		return Assignee, true
	case "acceptor":
		return Acceptor, true
	}
	return 0, false
}

// Status is ESI's statuses folded into what the page needs.
type Status uint8

const (
	Outstanding Status = iota + 1
	InProgress
	Finished
	// Closed: cancelled, rejected, failed, deleted or reversed.
	Closed
)

func (s Status) String() string {
	switch s {
	case Outstanding:
		return "outstanding"
	case InProgress:
		return "in_progress"
	case Finished:
		return "finished"
	case Closed:
		return "closed"
	}
	return "invalid"
}

// ParseStatus reads the stored text.
func ParseStatus(s string) (Status, bool) {
	switch s {
	case "outstanding":
		return Outstanding, true
	case "in_progress":
		return InProgress, true
	case "finished":
		return Finished, true
	case "closed":
		return Closed, true
	}
	return 0, false
}

// Open is a status an obligation can still be acted on in.
func (s Status) Open() bool { return s == Outstanding || s == InProgress }

// NormalizeStatus folds an ESI status. An unknown one is not guessed.
func NormalizeStatus(raw string) (Status, bool) {
	switch raw {
	case "outstanding":
		return Outstanding, true
	case "in_progress":
		return InProgress, true
	case "finished", "finished_issuer", "finished_contractor":
		return Finished, true
	case "cancelled", "rejected", "failed", "deleted", "reversed":
		return Closed, true
	}
	return 0, false
}

// Phase is what a contract is now, with the clock applied. ESI keeps "outstanding" after the
// expiry.
type Phase uint8

const (
	Open Phase = iota + 1
	Expired
	PhaseInProgress
	// Overdue: an accepted courier past its time to complete.
	Overdue
	Settled
	PhaseClosed
)

func (p Phase) String() string {
	switch p {
	case Open:
		return "open"
	case Expired:
		return "expired"
	case PhaseInProgress:
		return "in_progress"
	case Overdue:
		return "overdue"
	case Settled:
		return "settled"
	case PhaseClosed:
		return "closed"
	}
	return "invalid"
}

// Live is a phase in which the obligation still counts: open, in progress or overdue.
func (p Phase) Live() bool { return p == Open || p == PhaseInProgress || p == Overdue }

// Perspective is the ISK as the character sees it.
type Perspective struct{ IskIn, IskOut money.Price }

// PerspectiveOf converts ESI terms, which are the issuer's: the issuer receives the price and pays
// the reward; the assignee or acceptor receives the reward and pays the price. Courier rewards
// follow the same rule, and a courier's collateral is never a price.
func PerspectiveOf(role Role, price, reward money.Price) Perspective {
	if role == Issuer {
		return Perspective{IskIn: price, IskOut: reward}
	}
	return Perspective{IskIn: reward, IskOut: price}
}

// Side is which way an item moves for the character.
type Side uint8

const (
	Give Side = iota + 1
	Receive
)

func (s Side) String() string {
	switch s {
	case Give:
		return "give"
	case Receive:
		return "receive"
	}
	return "invalid"
}

// ParseSide reads the stored text.
func ParseSide(s string) (Side, bool) {
	switch s {
	case "give":
		return Give, true
	case "receive":
		return Receive, true
	}
	return 0, false
}

// SideOf says which side an item is on: included items come from the issuer, the others are asked
// of the other side.
func SideOf(role Role, included bool) Side {
	if (role == Issuer) == included {
		return Give
	}
	return Receive
}

const dayMillis = int64(24 * 60 * 60 * 1000)

// DeadlineOf is when the obligation must be settled: an open contract's expiry, or an accepted
// courier's acceptance plus its days. Settled and closed contracts are not due. nil when the
// courier has no acceptance time or days, or the sum does not fit.
func DeadlineOf(kind Kind, status Status, expires clock.Millis, accepted *clock.Millis, days *uint32) *clock.Millis {
	switch status {
	case Outstanding:
		return &expires
	case InProgress:
		if kind != Courier {
			return &expires
		}
		if accepted == nil || days == nil {
			return nil
		}
		span := int64(*days) * dayMillis // at most 2^32 days: fits
		if int64(*accepted) > math.MaxInt64-span {
			return nil
		}
		due := clock.Millis(int64(*accepted) + span)
		return &due
	}
	return nil
}

// PhaseOf applies the clock. An open contract is expired at its deadline; an accepted courier is
// overdue strictly after it.
func PhaseOf(status Status, deadline *clock.Millis, now clock.Millis) Phase {
	switch status {
	case Outstanding:
		if deadline != nil && now >= *deadline {
			return Expired
		}
		return Open
	case InProgress:
		if deadline != nil && now > *deadline {
			return Overdue
		}
		return PhaseInProgress
	case Finished:
		return Settled
	}
	return PhaseClosed
}
