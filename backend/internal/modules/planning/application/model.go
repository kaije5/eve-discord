package application

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Limits of a goal. Quantities are bounded by inventory's reservation limit.
const (
	MaxQuantity    = 2_147_483_647
	MaxLines       = 50
	MaxText        = 80
	MaxActiveGoals = 200
	// RefPrefix starts every requirement reference planning writes: planning:{goal}:{line}:{revision}.
	RefPrefix = "planning:"
)

// Settings are the behaviour switches of one deployment.
type Settings struct {
	// SuggestionsEnabled false makes refresh write no suggestion, close open ones and refuse
	// Commit. Goals, receipts, plan links and exports keep working, and committed suggestions are
	// never touched.
	SuggestionsEnabled bool
}

// GoalState is where a goal stands. The values are the wire names.
type GoalState string

const (
	GoalActive GoalState = "active"
	// GoalCompleted: the linked industry plan was delivered.
	GoalCompleted GoalState = "completed"
	GoalCancelled GoalState = "cancelled"
)

// SuggestionKind is what a suggestion asks the pilot to do.
type SuggestionKind string

const (
	Pickup   SuggestionKind = "pickup"
	Shopping SuggestionKind = "shopping"
)

// SuggestionStatus is where a suggestion stands.
type SuggestionStatus string

const (
	// Open is owned by the planner: rewritten or superseded by refresh.
	Open SuggestionStatus = "open"
	// Committed is accepted by the pilot. The planner never changes or cancels it.
	Committed  SuggestionStatus = "committed"
	Superseded SuggestionStatus = "superseded"
	Fulfilled  SuggestionStatus = "fulfilled"
	// Missed is a committed pickup whose forecast ran out before the goods arrived.
	Missed SuggestionStatus = "missed"
	// Replanned is a missed pickup the pilot replanned.
	Replanned SuggestionStatus = "replanned"
)

// ExceptionKind is a situation the planner leaves for the pilot.
type ExceptionKind string

const (
	MissedPickup ExceptionKind = "missed_pickup"
	// CommittedOutdated: a committed suggestion no longer matches the goal.
	CommittedOutdated ExceptionKind = "committed_outdated"
)

// LineSpec is one input of a goal. Lines are identified by type inside a goal.
type LineSpec struct {
	TypeID   id.Type
	Quantity uint64
	Policy   domain.Policy
	// BuildGoal is the goal that makes this part. It is required for a build line and refused for
	// any other (ADR 0046).
	BuildGoal string
}

// NewGoal is a goal to create.
type NewGoal struct {
	Name          string
	ProductTypeID id.Type
	// Units of the product the pilot wants.
	Units uint64
	// Source and LocationID say where the inputs are expected to be.
	Source     inventory.Source
	LocationID uint64
	Lines      []LineSpec
}

// GoalEdit replaces the goal's name, units and inputs. A line whose type is missing is retired; a
// new type is a new line; a changed quantity or policy raises the line's revision.
type GoalEdit struct {
	Name  string
	Units uint64
	Lines []LineSpec
}

// LinePosition is how one input stands. For an active goal the four amounts add up to Quantity.
// A consumed goal shows all four as zero.
type LinePosition struct {
	LineNo   uint32
	Revision uint32
	TypeID   id.Type
	Quantity uint64
	Policy   domain.Policy
	// BuildGoal is the goal that builds this part; empty unless Policy is build.
	BuildGoal string
	// Received is the units already received through confirmed pickups and delivered trip lines.
	Received  uint64
	NeededNow uint64
	// ExpectedLocally is forecast only: never owned, never reservable.
	ExpectedLocally uint64
	StillToBuy      uint64
	// ToBuild is what a build line's child goal still has to make; 0 for every other policy.
	ToBuild uint64
	// Blocked: a committed pickup was missed and the line waits for an explicit replan.
	Blocked bool
}

// SuggestionView is one suggestion of a goal.
type SuggestionView struct {
	ID           string
	LineNo       uint32
	LineRevision uint32
	TypeID       id.Type
	Kind         SuggestionKind
	Quantity     uint64
	Status       SuggestionStatus
	// RequirementRef is planning:{goal}:{line}:{revision}; the pilot puts it on the trip line that
	// fulfils the shopping suggestion so the delivery is found again.
	RequirementRef string
	// DueAt is when a pickup's forecast ends, if bounded.
	DueAt *clock.Millis
	// Received is the units received for this line so far, by this suggestion's kind of receipt.
	Received uint64
}

// ExceptionView is a situation of a line the pilot must look at.
type ExceptionView struct {
	GoalID string
	LineNo uint32
	Kind   ExceptionKind
}

// GoalView is a goal with its positions, suggestions and exceptions.
type GoalView struct {
	ID            string
	Name          string
	ProductTypeID id.Type
	Units         uint64
	Source        inventory.Source
	LocationID    uint64
	State         GoalState
	Version       uint64
	PlanID        *string
	// InputsConsumed: the linked job has taken its inputs. Set once.
	InputsConsumed bool
	// DeliveredOutput is the output the linked plan delivered; nil for finished but undelivered.
	DeliveredOutput   *uint64
	SurplusExportable uint64
	Exported          uint64
	Lines             []LinePosition
	Suggestions       []SuggestionView
	Exceptions        []ExceptionView
}

// Overview is every goal of a workspace.
type Overview struct {
	Goals []GoalView
	// SuggestionsEnabled is false while suggestions are switched off.
	SuggestionsEnabled bool
}

// DeliveredLine is one trip return line carrying a requirement reference, with what was delivered.
type DeliveredLine struct {
	// LineID is the trip line's id; one receipt per line.
	LineID         string
	RequirementRef string
	TypeID         id.Type
	Planned        uint64
	// Delivered is the cumulative delivered total of the line.
	Delivered uint64
}

// ---- stored rows

// ReceiptKind is where a receipt comes from.
type ReceiptKind string

const (
	FromPickup ReceiptKind = "pickup"
	FromTrip   ReceiptKind = "trip"
)

// LineRow is a line as stored.
type LineRow struct {
	LineNo   uint32
	TypeID   id.Type
	Quantity uint64
	Policy   domain.Policy
	Revision uint32
	Active   bool
	// BuildGoal is the child goal of a build line; empty for any other policy.
	BuildGoal string
}

// SuggestionRow is a suggestion as stored.
type SuggestionRow struct {
	ID           string
	LineNo       uint32
	LineRevision uint32
	Kind         SuggestionKind
	TypeID       id.Type
	Quantity     uint64
	Status       SuggestionStatus
	DueAt        *clock.Millis
	CommittedAt  *clock.Millis
	// ReceivedBaseline is the receipts of its kind already on the line when it was committed.
	ReceivedBaseline uint64
}

// ReceiptRow is an external record attributed to one line, once.
type ReceiptRow struct {
	GoalID   string
	LineNo   uint32
	Kind     ReceiptKind
	SourceID string
	Quantity uint64
}

// GoalRow is a goal as stored, with its lines and suggestions.
type GoalRow struct {
	ID              string
	Name            string
	Product         id.Type
	Units           uint64
	Source          inventory.Source
	LocationID      uint64
	State           GoalState
	PlanID          *string
	ConsumedAt      *clock.Millis
	DeliveredOutput *uint64
	Version         uint64
	Lines           []LineRow
	Suggestions     []SuggestionRow
	Exported        uint64
}

// Snapshot is everything a workspace holds, read in one snapshot.
type Snapshot struct {
	Goals []GoalRow
	// Receipts of every goal: a source record is attributed once across all of them.
	Receipts []ReceiptRow
}

// NewGoalRow is a goal to insert.
type NewGoalRow struct {
	ID, Name   string
	Product    id.Type
	Units      uint64
	Source     inventory.Source
	LocationID uint64
	Lines      []LineSpec
}

// SuggestionWrite is a suggestion the planner wants open: inserted, or rewritten while still open.
type SuggestionWrite struct {
	ID       string
	LineNo   uint32
	Revision uint32
	Kind     SuggestionKind
	TypeID   id.Type
	Quantity uint64
	DueAt    *clock.Millis
}

// StatusChange is a guarded status change: it applies only if the suggestion still has From.
type StatusChange struct {
	ID       string
	From, To SuggestionStatus
}

// ReceiptWrite attributes (or raises) one external record on a line.
type ReceiptWrite struct {
	LineNo   uint32
	Kind     ReceiptKind
	SourceID string
	Quantity uint64
}

// RefreshWrite is everything one refresh writes. Every part is idempotent.
type RefreshWrite struct {
	Receipts        []ReceiptWrite
	Consumed        bool
	DeliveredOutput *uint64
	Completed       bool
	ClearPlan       bool
	Suggestions     []SuggestionWrite
	StatusChanges   []StatusChange
	// SupersedeOpen closes every open suggestion of the goal (suggestions off, goal consumed).
	SupersedeOpen bool
}

// Empty is true when the refresh writes nothing.
func (w RefreshWrite) Empty() bool {
	return len(w.Receipts) == 0 && !w.Consumed && w.DeliveredOutput == nil && !w.Completed &&
		!w.ClearPlan && len(w.Suggestions) == 0 && len(w.StatusChanges) == 0 && !w.SupersedeOpen
}
