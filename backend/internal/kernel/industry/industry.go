// Package industry holds the shared types of manufacturing plans (ADR 0034) and of filling them
// from EVE data (ADR 0038) that independently developed participants must agree on: blueprints,
// plans, job status, preview lines and the outcomes of the use cases. It has no behavior beyond
// naming. Only the industry module decides what a plan may do; stock is reached only through
// inventory's reservations.
package industry

import (
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// BlueprintKind says whether a blueprint has unlimited runs (an original) or a finite number (a
// copy).
type BlueprintKind uint8

const (
	Original BlueprintKind = iota + 1
	Copy
)

// String is the wire token.
func (k BlueprintKind) String() string {
	switch k {
	case Original:
		return "original"
	case Copy:
		return "copy"
	}
	return "invalid"
}

// Material is one recipe line: the base quantity per run, before any reduction.
type Material struct {
	Type id.Type
	Base uint64
}

// NewBlueprint is a blueprint the pilot holds, with the recipe the plan will use. RecipeVersion
// names where the recipe came from (an SDE build, or a label the pilot typed).
type NewBlueprint struct {
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	Kind          BlueprintKind
	// RunsRemaining is set exactly for a copy.
	RunsRemaining *uint64
	// ME is the material efficiency level, 0 to 10. TE is the time efficiency level, 0 to 20; it
	// does not change quantities.
	ME, TE        uint8
	Owner         *id.Character
	RecipeVersion string
	Materials     []Material
}

// BlueprintView is a stored blueprint.
type BlueprintView struct {
	ID            string
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	Kind          BlueprintKind
	RunsRemaining *uint64
	// CommittedRuns are the runs of the live plan using this blueprint: a copy can only start
	// RunsRemaining less CommittedRuns more.
	CommittedRuns uint64
	ME, TE        uint8
	Owner         *id.Character
	RecipeVersion string
	Materials     []Material
}

// NewPlan is a request to plan one manufacturing job.
type NewPlan struct {
	BlueprintID string
	Name        string
	Runs        uint64
	// FacilityModifiersBP are facility and rig reductions in basis points of one percent (1.0 % is
	// 100). Each applies on its own: the in-game preview multiplies them, it does not add them.
	FacilityModifiersBP []uint32
	// InstallFee is nil when unknown. Unknown is never shown as zero.
	InstallFee *money.Price
	// Source and LocationID say where the inputs are.
	Source     inventory.Source
	LocationID uint64
}

// JobStatus is what a plan looks like to the pilot. Finished is a job whose end time passed and
// whose output was not delivered: that output is not stock.
type JobStatus uint8

const (
	Reserved JobStatus = iota + 1
	Running
	Finished
	Delivered
	Cancelled
)

// String is the wire token.
func (s JobStatus) String() string {
	switch s {
	case Reserved:
		return "reserved"
	case Running:
		return "running"
	case Finished:
		return "finished"
	case Delivered:
		return "delivered"
	case Cancelled:
		return "cancelled"
	}
	return "invalid"
}

// PlanInputView is one input of a plan.
type PlanInputView struct {
	Type            id.Type
	Quantity        uint64
	ReservationHeld bool
}

// PlanView is a stored plan.
type PlanView struct {
	ID          string
	Name        string
	BlueprintID string
	ProductType id.Type
	Runs        uint64
	// FacilityModifiersBP are the reductions the quantities were computed with.
	FacilityModifiersBP []uint32
	Inputs              []PlanInputView
	Status              JobStatus
	EndsAt              *clock.Millis
	InstallFee          *money.Price
	// ExpectedOutput is runs times products per run.
	ExpectedOutput uint64
	// DeliveredOutput is set only after delivery. Finished but undelivered output is never
	// counted here.
	DeliveredOutput *uint64
	Version         uint64
}

// Overview is everything the console shows.
type Overview struct {
	Blueprints []BlueprintView
	Plans      []PlanView
	// PlansEnabled is false while new plans are frozen. Existing plans keep working.
	PlansEnabled bool
}

// ShortfallLine is one input short of the plan: how many are needed and how many are free.
type ShortfallLine struct {
	Type              id.Type
	Needed, Available uint64
}

// PreviewLine is one line the pilot read from the in-game install dialog.
type PreviewLine struct {
	Type   id.Type
	InGame uint64
}

// DiffKind is how one preview line relates to the plan.
type DiffKind uint8

const (
	// DiffMatch: both agree.
	DiffMatch DiffKind = iota + 1
	// DiffDiffers: both list the type with different quantities.
	DiffDiffers
	// DiffNotInPreview: the plan needs it; the pilot did not list it.
	DiffNotInPreview
	// DiffNotInPlan: the pilot listed it; the plan does not use it.
	DiffNotInPlan
)

// String is the wire token.
func (k DiffKind) String() string {
	switch k {
	case DiffMatch:
		return "match"
	case DiffDiffers:
		return "differs"
	case DiffNotInPreview:
		return "not_in_preview"
	case DiffNotInPlan:
		return "not_in_plan"
	}
	return "invalid"
}

// PreviewDiff is one difference. Ours is meaningful for every kind but DiffNotInPlan, InGame for
// DiffDiffers and DiffNotInPlan; DiffMatch carries the agreed quantity in Ours.
type PreviewDiff struct {
	Kind   DiffKind
	Type   id.Type
	Ours   uint64
	InGame uint64
}

// Outcomes of the industry use cases. Texts are safe to show.
var (
	ErrNotFound = errors.New("not found")
	// ErrConflict: the entry changed, is already in use or is in the wrong state.
	ErrConflict = errors.New("the entry changed, is already in use or is in the wrong state")
	// ErrFrozen: new plans are frozen.
	ErrFrozen = errors.New("new plans are frozen")
	// ErrUnavailable: industry or the stock it needs is unavailable.
	ErrUnavailable = errors.New("industry is unavailable")
)

// InvalidError is a request the caller can fix. Message is safe to show.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

// Invalid returns an *InvalidError.
func Invalid(message string) error { return &InvalidError{Message: message} }

// ShortfallError lists every input that is short. errors.Is(err, ErrShortfall) matches it.
type ShortfallError struct{ Lines []ShortfallLine }

// ErrShortfall matches any *ShortfallError.
var ErrShortfall = errors.New("not enough free stock for this plan")

func (e *ShortfallError) Error() string        { return ErrShortfall.Error() }
func (e *ShortfallError) Is(target error) bool { return target == ErrShortfall }
