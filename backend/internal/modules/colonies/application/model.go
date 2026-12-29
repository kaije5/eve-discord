// Package application holds the colonies use cases: the console (labeled views and pickups), the
// sync of a character's colonies, extractor reminders, the Today source and erasure. It owns the
// narrow interfaces it needs from storage, ESI and delivery; adapters implement them.
package application

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
)

// StoredLayout is a layout and when ESI was read for it.
type StoredLayout struct {
	Layout     domain.Layout
	ObservedAt clock.Millis
}

// PickupState is where a pickup stands.
type PickupState uint8

const (
	Proposed PickupState = iota + 1
	Confirmed
)

func (s PickupState) String() string {
	if s == Confirmed {
		return "confirmed"
	}
	return "proposed"
}

// Pickup is a pickup as stored. ConfirmKey is the idempotency key of the confirmation, set only
// when confirmed; it never leaves the module.
type Pickup struct {
	ID          string
	Character   id.Character
	PlanetID    uint64
	Type        id.Type
	Proposed    uint64
	Basis       colonies.Basis // Observed or Assumed
	State       PickupState
	Collected   *uint64
	ConfirmKey  string
	ProposedAt  clock.Millis
	ConfirmedAt *clock.Millis
}

// PickupView is a pickup as the pilot sees it.
type PickupView struct {
	ID        string
	Character id.Character
	PlanetID  uint64
	Type      id.Type
	// Proposed is what was proposed, from a forecast or an observation.
	Proposed colonies.Quantity
	// Collected is what the pilot reported collecting; nil until confirmed.
	Collected   *uint64
	State       PickupState
	ProposedAt  clock.Millis
	ConfirmedAt *clock.Millis
}

// PinView is a pin as shown.
type PinView struct {
	PinID  uint64
	Type   id.Type
	Expiry *clock.Millis
	// Contents.Observed is false when ESI reported none for this pin.
	Contents domain.Contents
}

// ColonyView is one colony with its flags and forecasts. Every forecast is Assumed.
type ColonyView struct {
	Character  id.Character
	PlanetID   uint64
	PlanetType string
	LastUpdate clock.Millis
	ObservedAt clock.Millis
	Pins       []PinView
	Flags      []colonies.Flag
	Expected   []colonies.ExpectedLine
}

// Overview is what the web layer and Today read.
type Overview struct {
	Colonies []ColonyView
	Pickups  []PickupView
}
