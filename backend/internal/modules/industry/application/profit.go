package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

// The reads the profit finder needs of industry (L04, ADR 0047): owned manufacturing blueprints,
// a character's sale fee rates, and (in installs.go) job time for a character. All are reads of
// what the last sync stored; nothing is written, reserved or fetched from ESI.

// Skill ids of the sale fees (ESI).
const (
	AccountingSkill      uint32 = 16622
	BrokerRelationsSkill uint32 = 3446
)

// MaxCandidates bounds one candidate read. It equals the most blueprints one character can have
// stored, so no single character's list is cut by it.
const MaxCandidates = MaxBlueprints

// OwnedRow is one stored owned blueprint joined to its SDE recipe, as the store reads it.
type OwnedRow struct {
	Character     id.Character
	ItemID        uint64
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	BaseSeconds   uint64
	Materials     []industry.Material
	Kind          industry.BlueprintKind
	ME, TE        uint8
	RunsRemaining *uint64
	CommittedRuns uint64
	// ObservedAt is when ESI generated the character's blueprint list; SyncedAt is when it was
	// stored. Nil SyncedAt means the list has no recorded sync.
	ObservedAt *clock.Millis
	SyncedAt   *clock.Millis
}

// CandidateSource is what Candidates needs from storage. The consumer owns this interface; the
// PostgreSQL store implements it.
type CandidateSource interface {
	// OwnedCandidates returns the owned manufacturing blueprints of the workspace that have an SDE
	// recipe, leaving out a copy with no runs left, ordered by blueprint type id, character id and
	// item id, at most limit rows, all read from one snapshot.
	OwnedCandidates(ctx context.Context, ws id.Workspace, limit int) ([]OwnedRow, error)
}

// Candidates lists the blueprints a pilot owns that can be built now.
type Candidates struct {
	src   CandidateSource
	clock clock.Clock
}

// NewCandidates returns the read.
func NewCandidates(src CandidateSource, clk clock.Clock) *Candidates {
	return &Candidates{src: src, clock: clk}
}

// List returns the owned manufacturing blueprints of the workspace, each with its recipe, ME, TE,
// runs left, committed runs and owning character. The order is blueprint type id, character id,
// item id, so two reads of the same data agree and a limit keeps the same first rows. A copy with
// no runs left is not listed. A limit below one is refused; a limit above MaxCandidates is
// MaxCandidates.
func (c *Candidates) List(ctx context.Context, ws id.Workspace, limit int) ([]industry.OwnedCandidate, error) {
	if limit < 1 {
		return nil, industry.Invalid("A candidate list needs a limit of at least one.")
	}
	limit = min(limit, MaxCandidates)
	rows, err := c.src.OwnedCandidates(ctx, ws, limit)
	if err != nil {
		return nil, profitReadFailure(err)
	}
	now := c.clock.Now()
	out := make([]industry.OwnedCandidate, len(rows))
	for i, r := range rows {
		out[i] = industry.OwnedCandidate{
			Character: r.Character, ItemID: r.ItemID, BlueprintType: r.BlueprintType, ProductType: r.ProductType,
			ProductPerRun: r.ProductPerRun, BaseSeconds: r.BaseSeconds, Materials: r.Materials,
			Kind: r.Kind, ME: r.ME, TE: r.TE, RunsRemaining: r.RunsRemaining, CommittedRuns: r.CommittedRuns,
			Freshness: freshness(industry.SourceBlueprints, now, r.ObservedAt, r.SyncedAt, blueprintsStale),
		}
	}
	return out, nil
}

// profitReadFailure keeps a fault as it is and classifies any other failed read as transient.
func profitReadFailure(err error) error {
	var f *fault.Error
	if err == nil || fault.IsCancellation(err) || errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "the industry data could not be read", err)
}

// Selling answers what a character pays to sell.
type Selling struct {
	store FillStore
	clock clock.Clock
}

// NewSelling returns the read.
func NewSelling(store FillStore, clk clock.Clock) *Selling {
	return &Selling{store: store, clock: clk}
}

// Rates are the character's sales tax (Accounting) and broker fee (Broker Relations) in basis
// points, or every reason they are unknown. They are unknown when the skills were never synced (no
// skills scope, or not yet read: no_skills) and when the synced skills are older than their limit
// (stale_skills); neither case assumes the base rate. A skill the character lacks is absent from a
// synced list and counts as level zero. Standings count as zero because the station owner is not
// known here, so the broker fee is the highest the skills can give and is never understated. The
// freshness of the skills is always returned.
func (s *Selling) Rates(ctx context.Context, ws id.Workspace, ch id.Character) (industry.CharacterFees, error) {
	state, haveState, err := s.store.ObservationState(ctx, ws, ch, ObsSkills)
	if err != nil {
		return industry.CharacterFees{}, profitReadFailure(err)
	}
	var observed, synced *clock.Millis
	if haveState {
		observed, synced = state.ObservedAt, &state.SyncedAt
	}
	fresh := freshness(industry.SourceSkills, s.clock.Now(), observed, synced, skillsStale)
	out := industry.CharacterFees{Freshness: fresh}
	switch {
	case !haveState:
		out.Rates = industry.Lack[industry.FeeRates](industry.Unknown{Kind: industry.NoSkills})
		return out, nil
	case fresh.Stale:
		out.Rates = industry.Lack[industry.FeeRates](industry.Unknown{Kind: industry.StaleSkills})
		return out, nil
	}
	skills, have, err := s.store.SkillsOf(ctx, ws, ch)
	if err != nil {
		return industry.CharacterFees{}, profitReadFailure(err)
	}
	if !have {
		out.Rates = industry.Lack[industry.FeeRates](industry.Unknown{Kind: industry.NoSkills})
		return out, nil
	}
	out.Rates = industry.Have(industry.FeeRates{
		SalesTaxBP:  domain.SalesTaxBP(level(skills, AccountingSkill)),
		BrokerFeeBP: domain.BrokerFeeBP(level(skills, BrokerRelationsSkill), 0, 0),
	})
	return out, nil
}
