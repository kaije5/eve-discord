// Package colonies holds the shared types of Planetary Industry colonies (ADR 0035) that
// independently developed participants must agree on: how a quantity is known, what a forecast
// is and what a confirmed pickup is. It has no behavior beyond ordering and naming. Nothing here
// can be reserved or counted as stock: a forecast is an estimate. Goods become stock only through
// inventory, after a confirmed pickup shows up in an asset sync or is typed in.
package colonies

import (
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Basis says how a number is known. Assumed values are derived from observations with stated
// assumptions (constant yield, no storage limit); only Observed values were read from ESI.
type Basis uint8

const (
	BasisObserved Basis = iota + 1
	BasisAssumed
	BasisUnknown
)

// String is the wire token.
func (b Basis) String() string {
	switch b {
	case BasisObserved:
		return "observed"
	case BasisAssumed:
		return "assumed"
	case BasisUnknown:
		return "unknown"
	}
	return "invalid"
}

// Quantity is an amount and how it is known. Unknown carries no amount: unknown is not zero.
type Quantity struct {
	Amount *uint64
	Basis  Basis
}

func Observed(n uint64) Quantity { return Quantity{Amount: &n, Basis: BasisObserved} }
func Assumed(n uint64) Quantity  { return Quantity{Amount: &n, Basis: BasisAssumed} }
func Unknown() Quantity          { return Quantity{Basis: BasisUnknown} }

// FlagKind is what a colony needs the pilot to know. A colony has a set of flags.
type FlagKind uint8

// The order is the order flags are shown in.
const (
	// UnroutedExtractor: an extractor with no route out; its output goes nowhere.
	UnroutedExtractor FlagKind = iota + 1
	// MissingInputKind: a recipe input with no route into the factory (Flag.Type names it).
	MissingInputKind
	// UnknownRecipe: a factory whose recipe is not in the static data; nothing is forecast for it.
	UnknownRecipe
	// StorageUncertain: something is routed into a storage pin whose contents were not observed.
	StorageUncertain
	// StaleLayout: the layout is older than the staleness limit.
	StaleLayout
	// ExtractorExpired: the extractor's program has ended.
	ExtractorExpired
)

// String is the wire token.
func (k FlagKind) String() string {
	switch k {
	case UnroutedExtractor:
		return "unrouted_extractor"
	case MissingInputKind:
		return "missing_input"
	case UnknownRecipe:
		return "unknown_recipe"
	case StorageUncertain:
		return "storage_uncertain"
	case StaleLayout:
		return "stale_layout"
	case ExtractorExpired:
		return "extractor_expired"
	}
	return "invalid"
}

// Flag is one condition. Type is set only for a missing input.
type Flag struct {
	Kind FlagKind
	Type id.Type
}

// MissingInput is the flag for a recipe input that has no route into its factory.
func MissingInput(t id.Type) Flag { return Flag{Kind: MissingInputKind, Type: t} }

// Less orders flags by kind, then by type.
func (f Flag) Less(o Flag) bool {
	if f.Kind != o.Kind {
		return f.Kind < o.Kind
	}
	return f.Type < o.Type
}

// ExpectedKind is where an expected quantity comes from.
type ExpectedKind uint8

const (
	Extraction ExpectedKind = iota + 1
	Production
)

// String is the wire token.
func (k ExpectedKind) String() string {
	switch k {
	case Extraction:
		return "extraction"
	case Production:
		return "production"
	}
	return "invalid"
}

// ExpectedLine is a forecast. It has no reservation handle on purpose: only inventory decides
// what is available, and a forecast is never in inventory.
type ExpectedLine struct {
	Character id.Character
	PlanetID  uint64
	PinID     uint64
	Type      id.Type
	Kind      ExpectedKind
	// Quantity is always Assumed.
	Quantity Quantity
	// Until is where the forecast stops being valid (an extractor's expiry); nil when unbounded.
	Until *clock.Millis
	// ObservedAt is when the layout it was derived from was read.
	ObservedAt clock.Millis
}

// CollectedMovement is a pickup the pilot confirmed: the only colony quantity other modules may
// treat as moved.
type CollectedMovement struct {
	PickupID    string
	Character   id.Character
	PlanetID    uint64
	Type        id.Type
	Quantity    uint64
	ConfirmedAt clock.Millis
}

// Outcomes of the colonies use cases. Their text is safe to show.
var (
	ErrNotFound    = errors.New("not found")
	ErrInvalid     = errors.New("the request is not valid")
	ErrWrongState  = errors.New("the pickup is in a state that does not allow this")
	ErrConflict    = errors.New("the request conflicts with an earlier one")
	ErrDisabled    = errors.New("colonies are switched off")
	ErrUnavailable = errors.New("colonies are unavailable")
)
