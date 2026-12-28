// Package inventory holds the shared stock types that independently developed participants must
// agree on: group identity, availability numbers, reservation requests and typed outcomes. It
// has no behavior. Only the inventory module decides what is available (ADR 0030).
package inventory

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Source says where a quantity was observed. Manual entries are a source of their own and are
// never merged with a character's synced assets.
type Source struct {
	manual    bool
	character id.Character
}

func ManualSource() Source                  { return Source{manual: true} }
func CharacterSource(c id.Character) Source { return Source{character: c} }

func (s Source) IsManual() bool { return s.manual }

// Character returns the character of a non-manual source.
func (s Source) Character() (id.Character, bool) { return s.character, !s.manual }

func (s Source) String() string {
	if s.manual {
		return "manual"
	}
	return "character:" + strconv.FormatUint(s.character.Get(), 10)
}

// ParseSource reads "manual" or "character:<id>".
func ParseSource(text string) (Source, error) {
	if text == "manual" {
		return ManualSource(), nil
	}
	n, ok := strings.CutPrefix(text, "character:")
	if !ok || n == "" || n[0] == '+' || n[0] == '-' {
		return Source{}, fmt.Errorf("inventory: bad source %q", text)
	}
	v, err := strconv.ParseUint(n, 10, 64)
	if err != nil {
		return Source{}, fmt.Errorf("inventory: bad source %q", text)
	}
	return CharacterSource(id.NewCharacter(v)), nil
}

// GroupKey is one stack group: a source, a root location (station, structure, system, or a
// private id for manual entries) and an item type.
type GroupKey struct {
	Source     Source
	LocationID uint64
	TypeID     id.Type
}

// Compare orders groups by source (characters by id, before manual), location, then type.
func (a GroupKey) Compare(b GroupKey) int {
	switch {
	case a.Source.manual != b.Source.manual:
		if b.Source.manual {
			return -1
		}
		return 1
	case a.Source.character.Get() != b.Source.character.Get():
		return cmp64(a.Source.character.Get(), b.Source.character.Get())
	case a.LocationID != b.LocationID:
		return cmp64(a.LocationID, b.LocationID)
	}
	return cmp64(uint64(a.TypeID), uint64(b.TypeID))
}

func cmp64(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Availability is the numbers behind "available" for one group, from one snapshot. Eligible is
// confirmed on-hand stock; Deficit is reserved quantity no longer represented in Eligible.
type Availability struct {
	Eligible, Reserved, Floor, Available, Deficit uint64
}

// State of a reservation.
type State uint8

const (
	Active State = iota + 1
	Released
	Consumed
)

func (s State) String() string {
	switch s {
	case Active:
		return "active"
	case Released:
		return "released"
	case Consumed:
		return "consumed"
	}
	return "unknown"
}

// ReserveRequest holds Quantity units of one group. The same IdempotencyKey with the same body
// returns the same reservation; with a different body it conflicts. OwnerRef is opaque.
type ReserveRequest struct {
	IdempotencyKey string
	OwnerRef       string
	Group          GroupKey
	Quantity       uint64
}

// Reservation is a hold.
type Reservation struct {
	ID       id.Reservation
	Group    GroupKey
	Quantity uint64
	State    State
}

// Typed outcomes. Use errors.Is, and errors.As for InsufficientError. Texts are safe to show.
var (
	ErrDisabled    = errors.New("new reservations are switched off")
	ErrInvalid     = errors.New("the request is not valid")
	ErrNotFound    = errors.New("reservation not found")
	ErrWrongState  = errors.New("the reservation was already released or consumed")
	ErrConflict    = errors.New("that idempotency key was used for a different request")
	ErrUnavailable = errors.New("stock is unavailable")
)

// InsufficientError reports how many units were available when a hold was refused.
type InsufficientError struct{ Available uint64 }

func (e *InsufficientError) Error() string { return fmt.Sprintf("only %d available", e.Available) }

// MaxQuantity is the largest quantity of one request or stock entry.
const MaxQuantity = 2_147_483_647

// MaxTextLen bounds idempotency keys and owner references (characters).
const MaxTextLen = 100
