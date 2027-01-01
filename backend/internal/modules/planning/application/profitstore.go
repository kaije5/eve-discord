package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// ---- storage of the profit finder (L04, ADR 0047). Only the pilot's own choices are stored: the
// settings, the watchlist, hidden blueprints, dismissals and the figures last seen. No price is
// kept for ranking; the list is computed on every read.

// Limits of what one workspace stores for the profit finder (design 4.10).
const (
	// MaxProfitWatch is the size of the watchlist.
	MaxProfitWatch = 50
	// MaxProfitHidden and MaxProfitDismissals bound the hidden blueprints and the dismissed rows.
	MaxProfitHidden     = 500
	MaxProfitDismissals = 500
	// MaxProfitSeen bounds the last-seen rows; a new product beyond it replaces the row seen longest ago.
	MaxProfitSeen = 150
	// MaxProfitHubs is the length of the finder's hub list.
	MaxProfitHubs = 3
	// MinBatchRuns and MaxBatchRuns bound the runs of one batch; DefaultBatchRuns is the default.
	MinBatchRuns, MaxBatchRuns, DefaultBatchRuns = 1, 1000, 10
	// MaxAssumedME and MaxAssumedTE bound the assumed efficiencies of a watchlist item.
	MaxAssumedME, MaxAssumedTE = 10, 20
	// MaxFingerprint is the longest structure fingerprint a dismissal keeps, in bytes.
	MaxFingerprint = 200
)

// ErrProfitLimit: a list of the profit finder is full. The adapters map it to the code profit_limit.
var ErrProfitLimit = errors.New("planning: that profit finder list is full")

// ProfitObjective is the figure that sorts the list. The values are the wire names.
type ProfitObjective string

const (
	ObjectiveProfitPerHour ProfitObjective = "profit_per_hour"
	ObjectiveMargin        ProfitObjective = "margin"
	ObjectiveProfitPerM3   ProfitObjective = "profit_per_m3"
	ObjectiveBatchProfit   ProfitObjective = "batch_profit"
)

// Valid says whether o is one of the four objectives.
func (o ProfitObjective) Valid() bool {
	switch o {
	case ObjectiveProfitPerHour, ObjectiveMargin, ObjectiveProfitPerM3, ObjectiveBatchProfit:
		return true
	}
	return false
}

// PriceBasis is the sale price that ranks a row (D2). The values are the wire names.
type PriceBasis string

const (
	BasisInstant PriceBasis = "instant"
	BasisListed  PriceBasis = "listed"
)

// Valid says whether b is one of the two bases.
func (b PriceBasis) Valid() bool { return b == BasisInstant || b == BasisListed }

// ProfitSettings are the finder's settings of one workspace. Version 0 is the default that is
// stored nowhere: a workspace that never saved settings reads it, and the first save creates the row.
type ProfitSettings struct {
	Objective ProfitObjective
	Basis     PriceBasis
	// BatchRuns is the runs of one batch, MinBatchRuns to MaxBatchRuns.
	BatchRuns uint64
	// Hubs are the sale hubs, at most MaxProfitHubs; empty until the pilot sets one. ValuationHub is
	// one of them, or 0 when Hubs is empty.
	Hubs         []uint64
	ValuationHub uint64
	// BuildSource and BuildLocation say where the batch is built and whose stock is used; HasBuild is
	// false when none is set, and then no stock is considered.
	HasBuild      bool
	BuildSource   inventory.Source
	BuildLocation uint64
	// FeeCharacter is the character whose skills price a watchlist row the pilot does not own
	// (ADR 0047, amendment T11). The zero value means none was chosen and a default is used. It
	// never touches an owned row, which keeps its owner's skills.
	FeeCharacter id.Character
	// FacilityProfile is the named profile, or empty for the only profile.
	FacilityProfile string
	// MinMarginBP and ExposureCap are nullable filters: a pointer is nil when unset.
	MinMarginBP *uint64
	ExposureCap *money.Price
	Version     uint64
}

// DefaultProfitSettings are what a workspace with no stored settings reads (design 10, items 3 and 8).
func DefaultProfitSettings() ProfitSettings {
	return ProfitSettings{Objective: ObjectiveProfitPerHour, Basis: BasisInstant, BatchRuns: DefaultBatchRuns}
}

// ProfitWatchItem is a watchlist item: a product priced with an assumed blueprint it does not own (D1).
type ProfitWatchItem struct {
	Product   id.Type
	AssumedME uint8
	AssumedTE uint8
	AddedAt   clock.Millis
}

// ProfitDismissal hides a product until the evidence changes (design 4.8). Figure is the
// objective's figure when it was dismissed, unknown when there was none.
type ProfitDismissal struct {
	Product     id.Type
	Fingerprint string
	Figure      money.Opt[money.Amount]
	DismissedAt clock.Millis
}

// ProfitSeen is what the pilot last saw for a product: each figure is unknown when the row had none.
// ObservedAt is the oldest price observation behind the figures; SeenAt is when the page reported it.
type ProfitSeen struct {
	Product       id.Type
	Invested      money.Opt[money.Amount]
	Gross         money.Opt[money.Amount]
	Fees          money.Opt[money.Amount]
	Profit        money.Opt[money.Amount]
	ProfitPerHour money.Opt[money.Amount]
	ObservedAt    clock.Millis
	SeenAt        clock.Millis
}

// ProfitStore is planning's storage for the profit finder. Every method takes the workspace and
// reads or writes only its rows; another workspace's rows are never visible. A limit that is
// reached answers ErrProfitLimit, a stale settings version ErrConflict.
type ProfitStore interface {
	// ProfitSettings reads the settings, or the defaults at version 0.
	ProfitSettings(ctx context.Context, ws id.Workspace) (ProfitSettings, error)
	// PutProfitSettings replaces the settings if the stored version is the one given (0 when none
	// is stored) and returns the new version. A stale version is ErrConflict.
	PutProfitSettings(ctx context.Context, ws id.Workspace, s ProfitSettings, version uint64, now clock.Millis) (uint64, error)

	// ProfitWorkspaces lists the workspaces that saved a hub list, in a fixed order: the ones whose
	// market holds the repair at start must restore.
	ProfitWorkspaces(ctx context.Context) ([]id.Workspace, error)

	// ProfitWatch lists the watchlist in the order items were added.
	ProfitWatch(ctx context.Context, ws id.Workspace) ([]ProfitWatchItem, error)
	// PutProfitWatch adds an item or changes the assumed ME and TE of one already listed.
	PutProfitWatch(ctx context.Context, ws id.Workspace, item ProfitWatchItem, now clock.Millis) error
	// RemoveProfitWatch removes an item; removing one that is not listed is not an error.
	RemoveProfitWatch(ctx context.Context, ws id.Workspace, product id.Type) error

	// ProfitHidden lists the hidden blueprint types in ascending order.
	ProfitHidden(ctx context.Context, ws id.Workspace) ([]id.Type, error)
	HideBlueprint(ctx context.Context, ws id.Workspace, blueprint id.Type, now clock.Millis) error
	UnhideBlueprint(ctx context.Context, ws id.Workspace, blueprint id.Type) error

	// ProfitDismissals lists the dismissals by product.
	ProfitDismissals(ctx context.Context, ws id.Workspace) ([]ProfitDismissal, error)
	// DismissProfit records a dismissal; dismissing a product again replaces the earlier one.
	DismissProfit(ctx context.Context, ws id.Workspace, d ProfitDismissal) error
	RestoreProfit(ctx context.Context, ws id.Workspace, product id.Type) error

	// ProfitSeen reads the last-seen rows of the products; a product never seen is absent.
	ProfitSeen(ctx context.Context, ws id.Workspace, products []id.Type) (map[id.Type]ProfitSeen, error)
	// RecordProfitSeen replaces the last-seen row of a product.
	RecordProfitSeen(ctx context.Context, ws id.Workspace, s ProfitSeen) error
}
