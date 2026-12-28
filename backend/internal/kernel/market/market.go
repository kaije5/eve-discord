// Package market holds the shared result of a spot quote. Scope, side, observation time and
// freshness travel with the price so no consumer has to guess them; an absent price is never
// zero.
package market

import (
	"strconv"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// StructureIDStart: locations at or above this id are player structures; below it, NPC stations.
const StructureIDStart uint64 = 1_000_000_000_000

// Scope says which orders count.
type Scope struct {
	kind     scopeKind
	location uint64
}

type scopeKind uint8

const (
	region scopeKind = iota + 1
	npcStations
	location
)

func Region() Scope            { return Scope{kind: region} }
func NPCStations() Scope       { return Scope{kind: npcStations} }
func Location(id uint64) Scope { return Scope{kind: location, location: id} }
func (s Scope) Includes(loc uint64) bool {
	switch s.kind {
	case region:
		return true
	case npcStations:
		return loc < StructureIDStart
	case location:
		return loc == s.location
	}
	return false
}

// String is the wire name: region, npc_stations or location:<id>.
func (s Scope) String() string {
	switch s.kind {
	case region:
		return "region"
	case npcStations:
		return "npc_stations"
	case location:
		return "location:" + strconv.FormatUint(s.location, 10)
	}
	return "invalid"
}

// Side of the book: Sell is the lowest ask, Buy the highest bid.
type Side uint8

const (
	Sell Side = iota + 1
	Buy
)

// FreshnessKind is how current an observation is against the configured limit.
type FreshnessKind uint8

const (
	Fresh FreshnessKind = iota + 1
	Stale
	Unavailable
)

func (k FreshnessKind) String() string {
	switch k {
	case Fresh:
		return "fresh"
	case Stale:
		return "stale"
	case Unavailable:
		return "unavailable"
	}
	return "invalid"
}

// Freshness; Age is set only for Stale.
type Freshness struct {
	Kind FreshnessKind
	Age  time.Duration
}

// Observation is the best current price in a scope. Price is nil when no matching order exists.
type Observation struct {
	Price      *money.Price
	ObservedAt *clock.Millis
	Freshness  Freshness
}
