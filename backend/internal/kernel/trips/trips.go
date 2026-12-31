// Package trips holds the shared types of the one write that crosses from a planner to the trips
// of logistics: listing the trips that can still take a purchase and adding a return line to one.
// It has no behavior. Only logistics decides whether a trip takes a line (ADR 0032, ADR 0046).
package trips

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Failures a caller can tell apart. Anything else is an infrastructure failure of the provider.
var (
	// ErrNotFound: no such trip or hold in the actor's workspace (another workspace's id included).
	ErrNotFound = errors.New("trips: not found")
	// ErrConflict: the trip changed since the caller read it.
	ErrConflict = errors.New("trips: the trip changed; reload it and try again")
	// ErrPaused: dispatch is switched off, so no trip takes new work.
	ErrPaused = errors.New("trips: dispatch is paused")
	// ErrUnavailable: the provider could not answer.
	ErrUnavailable = errors.New("trips: trips are unavailable")
)

// Refused is a rule that stops the line: the trip is cancelled or under way, the hold does not
// accept or fit the item, the volume is unknown, or the request is malformed. Its text is one of the
// provider's fixed sentences and is safe to show to the pilot.
type Refused string

func (e Refused) Error() string { return string(e) }

// Hold is a place on a trip that takes cargo.
type Hold struct {
	ID              string
	Name            string
	CapacityMicroM3 uint64
	// Specialised holds take only Accepted; a general hold takes anything.
	Specialised bool
	Accepted    []id.Type
}

// OpenTrip is a trip that still takes a return line: not cancelled and not yet in transit.
// Logistics stores labels, not station ids, so the destination is text.
type OpenTrip struct {
	ID               string
	Name             string
	Version          uint64
	OriginLabel      string
	DestinationLabel string
	UpdatedAt        clock.Millis
	Holds            []Hold
}

// NewReturnLine is a purchase to bring back. RequirementRef is required and is the key of the
// call: the same reference, type and trip add one line however often it is sent.
type NewReturnLine struct {
	HoldID               string
	TypeID               id.Type
	Quantity             uint64
	RequirementRef       string
	ValueLimitHundredths *int64
}

// ReturnLines is what a planner may do to trips. A write takes the trip version the caller saw; a
// repeat of a line that is already there succeeds without it.
type ReturnLines interface {
	// OpenTrips lists the actor's own trips that take a return line, newest change first.
	OpenTrips(ctx context.Context, a actor.Actor) ([]OpenTrip, error)
	// AddReturnLine adds the line once per (trip, reference, type).
	AddReturnLine(ctx context.Context, a actor.Actor, trip string, version uint64, line NewReturnLine) error
}
