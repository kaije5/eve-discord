package application

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// ItemView is one item line of an obligation. Side is "give" or "receive"; Kind is "stack",
// "singleton" or "blueprint_copy".
type ItemView struct {
	Type     id.Type
	TypeName *string
	Quantity uint64
	Side     string
	Kind     string
}

// AppraisalLineView is one appraised line. Basis is "bid" or "ask". Status is priced, partial,
// stale, no_orders, not_collected, unknown_location or unpriced. Value is for PricedQuantity
// units and is an estimate.
type AppraisalLineView struct {
	Type           id.Type
	TypeName       *string
	Quantity       uint64
	Side           string
	Basis          string
	Status         string
	PricedQuantity uint64
	Value          money.Price
	LadderCut      bool
	ObservedAt     *clock.Millis
}

// AppraisalView is the estimate of one obligation. Every figure is an estimate except the stated
// terms.
type AppraisalView struct {
	Lines                               []AppraisalLineView
	ReceiveLiquidation, GiveReplacement money.Price
	IskIn, IskOut                       money.Price
	Complete                            bool
	NetEstimate                         *money.Amount
}

// StockCheckView is what the character could hand over of one requested item, from inventory.
// Available is nil when stock cannot answer (inventory off, or the answer failed).
type StockCheckView struct {
	Type      id.Type
	TypeName  *string
	Needed    uint64
	Available *uint64
}

// EvidenceView is one recorded fact. Kind is "accepted" or "completed".
type EvidenceView struct {
	Kind        string
	Actor       uint64
	At          clock.Millis
	FirstSeenAt clock.Millis
}

// PlaceView is a location and its name, when the static data has one.
type PlaceView struct {
	ID    uint64
	Label *string
}

// ObligationView is an obligation with the clock applied.
type ObligationView struct {
	ID string
	// Origin is "esi" or "manual"; Kind "item_exchange" or "courier"; Role "issuer", "assignee"
	// or "acceptor" (nil for manual entries); Phase "open", "expired", "in_progress", "overdue",
	// "settled" or "closed".
	Origin, Kind              string
	Role                      *string
	Phase                     string
	Title                     string
	Character                 *id.Character
	ContractID                *uint64
	Start, End                *PlaceView
	IskIn, IskOut, Collateral money.Price
	VolumeMicroM3             *uint64
	DeadlineAt                *clock.Millis
	IssuedAt                  *clock.Millis
	AcceptedAt                *clock.Millis
	CompletedAt               *clock.Millis
	// ItemsState is "none", "pending", "known", "hidden" or "sealed".
	ItemsState string
	Items      []ItemView
	Appraisal  *AppraisalView
	// AppraisalNote says why there is no appraisal: hidden, sealed, pending, none or not_open.
	AppraisalNote    string
	Stock            []StockCheckView
	Evidence         []EvidenceView
	EvidenceConflict bool
	// Vanished: an open contract that ESI no longer lists.
	Vanished bool
	// Reconciliation is not_required, awaiting_assets, needs_review, no_asset_data or acknowledged.
	Reconciliation string
	Version        uint64
	UpdatedAt      clock.Millis
}

// SourceView is the last complete import of a character.
type SourceView struct {
	Character      id.Character
	CommittedAt    clock.Millis
	ObservedAt     *clock.Millis
	SkippedInvalid uint32
	SkippedOther   uint32
}

// Overview is what the web layer and Today read.
type Overview struct {
	Obligations      []ObligationView
	Sources          []SourceView
	ImportsEnabled   bool
	RemindersEnabled bool
	// CommittedVolumeMicroM3 is the volume of couriers the character accepted and has not
	// settled, plus open manual ones.
	CommittedVolumeMicroM3 uint64
}

// ManualItemRequest is one item of a manual exchange as typed. Give: the character hands it over.
type ManualItemRequest struct {
	Type     uint32
	Quantity uint64
	Give     bool
}

// ManualRequest is a manual obligation as typed in the browser. ISK and volume stay text until the
// service parses them.
type ManualRequest struct {
	// Kind is "item_exchange" or "courier".
	Kind            string
	Title           string
	StartLocationID *uint64
	EndLocationID   *uint64
	IskIn, IskOut   string
	Collateral      string
	VolumeM3        *string
	ExpiresAt       *clock.Millis
	Items           []ManualItemRequest
}

// ManualStatus is what the player may set on a manual entry.
type ManualStatus uint8

const (
	ManualOpen ManualStatus = iota + 1
	ManualDone
	ManualCancelled
)
