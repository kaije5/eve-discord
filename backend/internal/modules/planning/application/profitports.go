package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// ---- industry ports of the profit finder (L04, ADR 0047). The consumer defines them; internal/app
// adapts industry, so planning imports no other module. Both are reads of what industry last
// stored: they fetch nothing from ESI, reserve nothing and write nothing.

// Candidate is one manufacturing blueprint a pilot owns, ready to be priced as a batch. The recipe
// carries the blueprint's own ME and TE in Owned.
type Candidate struct {
	// Character owns the blueprint; ItemID is its item id as ESI reports it.
	Character id.Character
	ItemID    uint64
	Product   id.Type
	Recipe    domain.Recipe
	// Unlimited is true for an original. For a copy RunsLeft is what ESI last reported and
	// CommittedRuns are the runs of live plans on it: the copy can build RunsLeft less
	// CommittedRuns more.
	Unlimited     bool
	RunsLeft      uint64
	CommittedRuns uint64
	// Stale says the character's blueprint list was last synced longer ago than its limit: the
	// blueprint may be gone.
	Stale bool
}

// OwnedRecipes is the industry read of what a pilot owns. Candidates lists every owned
// manufacturing blueprint of the workspace that can still build, a copy with no runs left
// excluded, in a fixed order (blueprint type id, character id, item id), at most limit of them.
// ForProducts gives the recipes of the asked products whether or not the pilot owns them, as
// Recipes does for the tree; a recipe carries Owned only for the best blueprint the pilot holds.
// A product nobody makes is absent.
type OwnedRecipes interface {
	Candidates(ctx context.Context, ws id.Workspace, limit int) ([]Candidate, error)
	ForProducts(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error)
}

// FeeUnknown says why a character's fee rates are unknown.
type FeeUnknown string

const (
	// FeeNoSkills: the character's skills were never synced (no skills scope, or not read yet).
	FeeNoSkills FeeUnknown = "no_skills"
	// FeeStaleSkills: the synced skills are older than their limit.
	FeeStaleSkills FeeUnknown = "stale_skills"
)

// FeeRates are a character's sale fees in basis points of one percent. When Known is false no
// rate is given and Reason says why: a base rate is never assumed. BrokerFeeBP counts standings as
// zero, so it is the highest the skills can give and is never understated.
type FeeRates struct {
	Known       bool
	SalesTaxBP  uint32
	BrokerFeeBP uint32
	Reason      FeeUnknown
	// Stale says the skills behind the rates are older than their limit or were never synced.
	Stale bool
}

// Selling is the industry read of what a character pays to sell.
type Selling interface {
	Rates(ctx context.Context, ws id.Workspace, ch id.Character) (FeeRates, error)
}
