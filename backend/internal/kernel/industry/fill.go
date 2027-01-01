package industry

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// FormulaVersion names the install-cost, job-time and fee formulas. A formula change bumps it,
// which brings the "not yet checked" label back until the owner records a new comparison.
const FormulaVersion = "l01-1"

// FormulaUncheckedLabel is the text shown beside every material and install-cost figure until the
// owner's in-game comparison.
const FormulaUncheckedLabel = "formula not yet checked in game"

// FormulaStatus says whether the owner has compared this formula version with the in-game install
// dialog.
type FormulaStatus uint8

const (
	NotYetChecked FormulaStatus = iota + 1
	Checked
)

// FormulaStatusOf is Checked only when the configured version equals FormulaVersion exactly.
func FormulaStatusOf(configured string) FormulaStatus {
	if configured == FormulaVersion {
		return Checked
	}
	return NotYetChecked
}

// Label is the text to show, empty once the formulas are checked.
func (s FormulaStatus) Label() string {
	if s == Checked {
		return ""
	}
	return FormulaUncheckedLabel
}

// UnknownKind is why a figure is unknown.
type UnknownKind uint8

const (
	// NoCostIndex: no cost index for the profile's system.
	NoCostIndex UnknownKind = iota + 1
	// NoAdjustedPrice: no adjusted price for the material Unknown.Type.
	NoAdjustedPrice
	NoFacilityProfile
	// NoSkills: skills have not been synced for the character.
	NoSkills
	// NoJobs: industry jobs have not been synced for the character.
	NoJobs
	// TooLarge: the value is too large to compute.
	TooLarge
	// StaleSkills: the character's skills were synced longer ago than their limit, so a level may
	// have changed.
	StaleSkills
	// NoCharacter: the figure needs a character's skills and none was named.
	NoCharacter
)

// String is the wire token.
func (k UnknownKind) String() string {
	switch k {
	case NoCostIndex:
		return "no_cost_index"
	case NoAdjustedPrice:
		return "no_adjusted_price"
	case NoFacilityProfile:
		return "no_facility_profile"
	case NoSkills:
		return "no_skills"
	case NoJobs:
		return "no_jobs"
	case TooLarge:
		return "too_large"
	case StaleSkills:
		return "stale_skills"
	case NoCharacter:
		return "no_character"
	}
	return "invalid"
}

// Unknown is one reason a figure is unknown. Type is set only for NoAdjustedPrice.
type Unknown struct {
	Kind UnknownKind
	Type id.Type
}

// Known is a figure or the reasons it is unknown. A figure is known exactly when Reasons is empty;
// an unknown figure is never zero.
type Known[T any] struct {
	Value   T
	Reasons []Unknown
}

// Have returns a known figure.
func Have[T any](v T) Known[T] { return Known[T]{Value: v} }

// Lack returns an unknown figure with its reasons (at least one).
func Lack[T any](reasons ...Unknown) Known[T] { return Known[T]{Reasons: reasons} }

// IsKnown reports whether Value may be used.
func (k Known[T]) IsKnown() bool { return len(k.Reasons) == 0 }

// FacilityProfile is what the pilot enters once about a facility, read from the in-game install
// dialog.
type FacilityProfile struct {
	Name     string
	SystemID uint32
	// FacilityTaxBP is the tax on the estimated item value, basis points of one percent.
	FacilityTaxBP uint32
	// JobCostBonusBP is the facility's job-cost reduction, basis points (0 to 10,000).
	JobCostBonusBP uint32
	// SurchargeBP is any surcharge on the estimated item value, basis points.
	SurchargeBP uint32
	// MaterialModifiersBP and TimeModifiersBP are structure and rig reductions, each on its own
	// (at most four).
	MaterialModifiersBP []uint32
	TimeModifiersBP     []uint32
	IsNPCStation        bool
}

// ObservedBlueprint is one blueprint a character holds, as ESI last reported it.
type ObservedBlueprint struct {
	ItemID        uint64
	BlueprintType id.Type
	Kind          BlueprintKind
	// RunsRemaining is the runs left on a copy; nil for an original.
	RunsRemaining *uint64
	ME, TE        uint8
	LocationID    uint64
	// Adopted is true when this blueprint is already a plan-facing blueprint.
	Adopted bool
}

// DataSource is a kind of observed or shared data.
type DataSource uint8

const (
	SourceBlueprints DataSource = iota + 1
	SourceJobs
	SourceSkills
	SourceCostIndices
	SourceAdjustedPrices
	SourceRecipes
)

// String is the wire token.
func (s DataSource) String() string {
	switch s {
	case SourceBlueprints:
		return "blueprints"
	case SourceJobs:
		return "jobs"
	case SourceSkills:
		return "skills"
	case SourceCostIndices:
		return "cost_indices"
	case SourceAdjustedPrices:
		return "adjusted_prices"
	case SourceRecipes:
		return "recipes"
	}
	return "invalid"
}

// DataFreshness says where a figure's data came from and how old it is.
type DataFreshness struct {
	Source DataSource
	// ObservedAt is when EVE generated the data; nil if the source never said.
	ObservedAt *clock.Millis
	// Stale: older than three times the source's sync interval, or never loaded.
	Stale bool
}

// ObservedBlueprints is a character's blueprints with their freshness.
type ObservedBlueprints struct {
	Blueprints []ObservedBlueprint
	Freshness  DataFreshness
}

// PrefillRequest asks for a plan draft.
type PrefillRequest struct {
	Character id.Character
	// ItemID is the blueprint's item id as ESI reports it.
	ItemID uint64
	Runs   uint64
	// Profile is the facility profile to use, by name. Empty leaves cost and time unknown.
	Profile string
}

// PlanDraft is a plan the pilot has not created yet, filled in from EVE data. Nothing in it is
// saved.
type PlanDraft struct {
	BlueprintType id.Type
	ProductType   id.Type
	Runs          uint64
	ME, TE        uint8
	// FacilityModifiersBP are the facility material reductions the quantities used. Empty when no
	// profile was chosen: then only ME was applied.
	FacilityModifiersBP []uint32
	// Materials are the quantity needed of each material for Runs runs, by the same rule as a
	// saved plan.
	Materials []Material
	// EIV is the estimated item value.
	EIV         Known[money.Price]
	InstallCost Known[money.Price]
	// JobSeconds is the job time with TE, facility and skill reductions.
	JobSeconds Known[uint64]
	// FreeSlots are the manufacturing jobs the character can still start.
	FreeSlots     Known[uint32]
	RecipeVersion string
	Freshness     []DataFreshness
	Formula       FormulaStatus
	// Label is non-empty while Formula is NotYetChecked.
	Label string
}

// JobMatchKind is how a plan relates to the jobs ESI reported for its blueprint.
type JobMatchKind uint8

const (
	// JobRunning: a manufacturing job for this blueprint and run count is running.
	JobRunning JobMatchKind = iota + 1
	// JobReadyToDeliver: the job's end time passed (or ESI says ready): finished, not delivered,
	// not stock.
	JobReadyToDeliver
	// NoJobSeen: no single matching job was seen.
	NoJobSeen
)

// String is the wire token.
func (k JobMatchKind) String() string {
	switch k {
	case JobRunning:
		return "running"
	case JobReadyToDeliver:
		return "ready_to_deliver"
	case NoJobSeen:
		return "no_job_seen"
	}
	return "invalid"
}

// PlanJobMatch is one plan with the observed job it matches. EndsAt is set unless Kind is NoJobSeen.
type PlanJobMatch struct {
	PlanID string
	Kind   JobMatchKind
	EndsAt clock.Millis
	// ObservedAt is when the job list was observed; nil if never.
	ObservedAt *clock.Millis
}
