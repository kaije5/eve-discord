// Package domain holds the colonies rules: the observed layout of a colony, the versioned recipe
// data, forecasts and flags, reminder timing and the bounds of a pickup. It knows no ESI, SQL or
// Discord types, and it reads no clock: time is an input. Nothing here reads or writes stock.
package domain

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Stack is an amount of one item type.
type Stack struct {
	Type   id.Type
	Amount uint64
}

// Contents is what ESI said a pin holds. Observed is false when ESI sent no contents for the pin:
// unobserved is not the same as empty.
type Contents struct {
	Observed bool
	Stacks   []Stack
}

// RoleKind is what a pin does for the forecast.
type RoleKind uint8

const (
	// RoleOther is storage, a launchpad, a command center or anything else.
	RoleOther RoleKind = iota
	RoleExtractor
	RoleFactory
)

// Extractor is an extractor's observed program.
type Extractor struct {
	Product     *id.Type
	CycleSecs   uint64
	QtyPerCycle uint64
	Heads       uint32
	Install     *clock.Millis
	Expiry      *clock.Millis
}

// Pin is one structure of a colony.
type Pin struct {
	PinID uint64
	Type  id.Type
	Role  RoleKind
	// Extractor is set when Role is RoleExtractor.
	Extractor Extractor
	// Schematic is the recipe a factory is set to; nil while it has none (Role is RoleFactory).
	Schematic *uint32
	Contents  Contents
}

// Route moves one content type between two pins.
type Route struct {
	RouteID     uint64
	Source      uint64
	Destination uint64
	ContentType id.Type
	// Quantity is a transfer batch, not units per cycle.
	Quantity uint64
}

// Layout is one colony as ESI reported it: what is built and what is routed where. Nothing here
// is a forecast.
type Layout struct {
	Character     id.Character
	PlanetID      uint64
	PlanetType    string
	SolarSystemID uint64
	UpgradeLevel  uint8
	// LastUpdate is ESI's last_update for the colony.
	LastUpdate clock.Millis
	Pins       []Pin
	Routes     []Route
}
