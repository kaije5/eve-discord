// Package attention holds the types every attention source and the Today console agree on
// (ADR 0039). Items are derived on every read: they leave when the evidence behind them
// changes, never because someone clicked "done".
package attention

import (
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Band places an item on the page, most urgent first; the numeric order is the display order.
type Band uint8

const (
	NeedsNow Band = iota + 1
	Blocked
	WorthALook
)

func (b Band) String() string {
	switch b {
	case NeedsNow:
		return "needs_now"
	case Blocked:
		return "blocked"
	case WorthALook:
		return "worth_a_look"
	}
	return "unknown"
}

// ParseBand reads the wire name of a band.
func ParseBand(s string) (Band, bool) {
	for _, b := range []Band{NeedsNow, Blocked, WorthALook} {
		if b.String() == s {
			return b, true
		}
	}
	return 0, false
}

// Item is one thing that needs the pilot. Key is stable for the same situation, unique inside a
// workspace, starts with the issuing module (`colonies:extractor:...`) and is never shown.
// Evidence fingerprints the facts the item rests on: a snooze holds only while it stays equal.
type Item struct {
	Key    string
	Source string
	Band   Band
	// Rank orders items inside a band when due times tie; lower first.
	Rank uint8
	// Due and ObservedAt are absent (nil) when unknown.
	Due        *clock.Millis
	Title      string
	Detail     *string
	Link       string // a path under /app/
	ObservedAt *clock.Millis
	Evidence   string
}

// Why a source gave no items. ErrDisabled is not a failure: the module is off.
var (
	ErrDisabled    = errors.New("the module is switched off")
	ErrUnavailable = errors.New("the module could not be read")
)

// SourceState is whether a source answered.
type SourceState uint8

const (
	SourceOK SourceState = iota + 1
	SourceUnavailable
)

func (s SourceState) String() string {
	if s == SourceOK {
		return "ok"
	}
	return "unavailable"
}

// SourceReport names a source that answered or failed. Disabled sources have no report.
type SourceReport struct {
	Module string
	State  SourceState
}

// View is what Today shows: ranked items, snoozed ones apart, and which sources answered.
type View struct {
	Items   []Item
	Snoozed []Item
	Sources []SourceReport
}

// Outcomes of the console operations.
var (
	ErrNotFound  = errors.New("not found")
	ErrTooMany   = errors.New("too many snoozed items; show some again first")
	ErrTodayDown = errors.New("today is unavailable")
)
