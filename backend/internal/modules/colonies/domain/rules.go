package domain

import (
	"errors"
	"math"
	"sort"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

func idType(v uint32) id.Type { return id.Type(v) }

// Forecast is an estimate before it is attached to a character and layout time. Every forecast is
// an assumption.
type Forecast struct {
	PinID  uint64
	Type   id.Type
	Kind   colonies.ExpectedKind
	Amount uint64
	Until  *clock.Millis
}

// Analysis is what one layout means at one instant.
type Analysis struct {
	Flags     []colonies.Flag
	Forecasts []Forecast
}

func satAdd(a, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return math.MaxUint64
}

func satMul(a, b uint64) uint64 {
	if a != 0 && b > math.MaxUint64/a {
		return math.MaxUint64
	}
	return a * b
}

// Analyze derives flags and forecasts from one observed layout at now.
//
// Assumptions, all Assumed in every view: an extractor yields its observed quantity per cycle every
// cycle until it expires (real yield decays); a factory makes whole cycles only from inputs already
// inside it, and inflow is not simulated; storage capacity is not modeled. A nil book makes every
// recipe unknown.
func Analyze(l Layout, book *Book, now clock.Millis, staleAfter time.Duration) Analysis {
	flags := map[colonies.Flag]bool{}
	var forecasts []Forecast

	if age := int64(now) - int64(l.LastUpdate); age > staleAfter.Milliseconds() {
		flags[colonies.Flag{Kind: colonies.StaleLayout}] = true
	}
	routedFrom := func(pin uint64) bool {
		for _, r := range l.Routes {
			if r.Source == pin {
				return true
			}
		}
		return false
	}
	routedTo := func(pin uint64, content id.Type) bool {
		for _, r := range l.Routes {
			if r.Destination == pin && r.ContentType == content {
				return true
			}
		}
		return false
	}

	for _, pin := range l.Pins {
		switch pin.Role {
		case RoleExtractor:
			e := pin.Extractor
			if !routedFrom(pin.PinID) {
				flags[colonies.Flag{Kind: colonies.UnroutedExtractor}] = true
			}
			if e.Expiry == nil {
				continue
			}
			if *e.Expiry <= now {
				flags[colonies.Flag{Kind: colonies.ExtractorExpired}] = true
				continue
			}
			if e.Product == nil || e.CycleSecs == 0 || e.CycleSecs > math.MaxUint64/1000 {
				continue
			}
			cycleMs := e.CycleSecs * 1000
			left := uint64(int64(*e.Expiry) - int64(now)) // positive: the expiry is after now
			if amount := satMul(left/cycleMs, e.QtyPerCycle); amount > 0 {
				until := *e.Expiry
				forecasts = append(forecasts, Forecast{PinID: pin.PinID, Type: *e.Product, Kind: colonies.Extraction, Amount: amount, Until: &until})
			}
		case RoleFactory:
			if pin.Schematic == nil {
				continue
			}
			recipe, ok := book.Recipe(*pin.Schematic)
			if !ok {
				flags[colonies.Flag{Kind: colonies.UnknownRecipe}] = true
				continue
			}
			for _, in := range recipe.Inputs {
				if !routedTo(pin.PinID, in.Type) {
					flags[colonies.MissingInput(in.Type)] = true
				}
			}
			if !pin.Contents.Observed {
				continue
			}
			cycles := uint64(math.MaxUint64)
			for _, in := range recipe.Inputs {
				var have uint64
				for _, s := range pin.Contents.Stacks {
					if s.Type == in.Type {
						have = satAdd(have, s.Amount)
					}
				}
				cycles = min(cycles, have/in.Amount)
			}
			if amount := satMul(cycles, recipe.Output.Amount); amount > 0 {
				forecasts = append(forecasts, Forecast{PinID: pin.PinID, Type: recipe.Output.Type, Kind: colonies.Production, Amount: amount})
			}
		}
	}

	// Storage is uncertain when something is routed into a storage pin whose contents were not observed.
	unobserved := func(pin uint64) bool {
		for _, p := range l.Pins {
			if p.PinID == pin && p.Role == RoleOther && !p.Contents.Observed {
				return true
			}
		}
		return false
	}
	for _, r := range l.Routes {
		if unobserved(r.Destination) {
			flags[colonies.Flag{Kind: colonies.StorageUncertain}] = true
			break
		}
	}

	out := Analysis{Forecasts: forecasts}
	for f := range flags {
		out.Flags = append(out.Flags, f)
	}
	sort.Slice(out.Flags, func(i, j int) bool { return out.Flags[i].Less(out.Flags[j]) })
	return out
}

// ReminderLeads are the lead times, tightest last. A reminder is unique per extractor, expiry and
// lead.
var ReminderLeads = [2]time.Duration{24 * time.Hour, 2 * time.Hour}

// ReminderState is where a reminder stands for one extractor expiry.
type ReminderState uint8

const (
	ReminderNotYet ReminderState = iota + 1
	ReminderDue
	// ReminderLapsed is too late for this lead: the extractor expired, or a tighter reminder covers it.
	ReminderLapsed
)

func (s ReminderState) String() string {
	switch s {
	case ReminderNotYet:
		return "not_yet"
	case ReminderDue:
		return "due"
	case ReminderLapsed:
		return "lapsed"
	}
	return "invalid"
}

// ReminderStateOf says where a reminder with lead stands for an extractor that expires at expiry.
// The longer lead lapses once the tighter one's window has begun, so one expiry never produces two
// messages at once; nothing is due at or after the expiry.
func ReminderStateOf(lead time.Duration, expiry, now clock.Millis) ReminderState {
	left := int64(expiry) - int64(now)
	if left <= 0 {
		return ReminderLapsed
	}
	tightest := ReminderLeads[len(ReminderLeads)-1]
	switch {
	case left > lead.Milliseconds():
		return ReminderNotYet
	case lead != tightest && left <= tightest.Milliseconds():
		return ReminderLapsed
	}
	return ReminderDue
}

// ErrOverBound means a pickup asks for more than the colony holds or will make.
var ErrOverBound = errors.New("the quantity is more than the colony holds or is expected to make")

// BoundPickup decides how a proposal for quantity of one type on a colony is known. What may be
// collected is the observed contents of its storage pins plus its forecast, and nothing else; a
// part above the observed contents is Assumed. Zero, or more than both, is ErrOverBound.
func BoundPickup(l Layout, a Analysis, t id.Type, quantity uint64) (colonies.Basis, error) {
	if quantity == 0 {
		return 0, ErrOverBound
	}
	var observed, forecast uint64
	for _, p := range l.Pins {
		if p.Role != RoleOther {
			continue
		}
		for _, s := range p.Contents.Stacks {
			if s.Type == t {
				observed = satAdd(observed, s.Amount)
			}
		}
	}
	for _, f := range a.Forecasts {
		if f.Type == t {
			forecast = satAdd(forecast, f.Amount)
		}
	}
	if quantity > satAdd(observed, forecast) {
		return 0, ErrOverBound
	}
	if quantity <= observed {
		return colonies.BasisObserved, nil
	}
	return colonies.BasisAssumed, nil
}
