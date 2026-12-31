package application

import (
	"context"
	"errors"
	"math/big"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

// installFigures is the estimated item value and the install cost of runs of a recipe at a
// facility: the one rule behind a draft plan and the build planner. A figure that cannot be
// computed carries every reason; it is never zero. A nil profile has no install cost.
func installFigures(ctx context.Context, store FillStore, profile *industry.FacilityProfile, materials []industry.Material, runs uint64) (eiv, install industry.Known[money.Price], err error) {
	types := make([]id.Type, len(materials))
	for i, m := range materials {
		types[i] = m.Type
	}
	prices, err := store.AdjustedPrices(ctx, types)
	if err != nil {
		return eiv, install, err
	}
	lines := make([]domain.PricedLine, len(materials))
	for i, m := range materials {
		lines[i] = domain.PricedLine{Base: m.Base, Price: prices[m.Type]}
	}
	eivValue, missing := domain.EIV(lines, runs)
	switch {
	case missing != nil:
		reasons := make([]industry.Unknown, len(missing))
		for i, idx := range missing {
			reasons[i] = industry.Unknown{Kind: industry.NoAdjustedPrice, Type: materials[idx].Type}
		}
		eiv = industry.Lack[money.Price](reasons...)
	default:
		if p, ok := toPrice(eivValue); ok {
			eiv = industry.Have(p)
		} else {
			eiv = industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge})
		}
	}
	install, err = installCost(ctx, store, profile, eivValue, eiv)
	return eiv, install, err
}

// installCost is the install cost, or every reason it is unknown.
func installCost(ctx context.Context, store FillStore, profile *industry.FacilityProfile, eiv *big.Int, known industry.Known[money.Price]) (industry.Known[money.Price], error) {
	if profile == nil {
		// Without a facility nothing else can be said; the price gaps are still worth naming.
		reasons := []industry.Unknown{{Kind: industry.NoFacilityProfile}}
		reasons = append(reasons, known.Reasons...)
		return industry.Lack[money.Price](reasons...), nil
	}
	index, haveIndex, err := store.CostIndex(ctx, profile.SystemID)
	if err != nil {
		return industry.Known[money.Price]{}, err
	}
	var unknown []industry.Unknown
	if !haveIndex {
		unknown = append(unknown, industry.Unknown{Kind: industry.NoCostIndex})
	}
	unknown = append(unknown, known.Reasons...)
	if !haveIndex || eiv == nil {
		return industry.Lack[money.Price](unknown...), nil
	}
	h, err := domain.InstallCost(eiv, domain.CostInputs{
		CostIndexPPB: index, JobCostBonusBP: profile.JobCostBonusBP,
		FacilityTaxBP: profile.FacilityTaxBP, SurchargeBP: profile.SurchargeBP,
	})
	if err != nil {
		return industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge}), nil
	}
	if p, ok := toPrice(new(big.Int).SetUint64(h)); ok {
		return industry.Have(p), nil
	}
	return industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge}), nil
}

// readFailure keeps a fault as it is and classifies any other failed read as transient.
func readFailure(err error) error {
	var f *fault.Error
	if err == nil || fault.IsCancellation(err) || errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "the install cost data could not be read", err)
}

// InstallRequest asks for the install cost of runs of a blueprint's manufacturing job.
type InstallRequest struct {
	Blueprint id.Type
	Runs      uint64
	// Profile names the facility profile the job runs in. Empty means the workspace's only profile.
	Profile string
}

// InstallEstimate is the install cost of a job, or every reason it is unknown. Stale says the
// shared cost data (indices and adjusted prices) is older than its limit or was never loaded; the
// cost is still given, so the pilot can see it, but it must not support a comparison.
type InstallEstimate struct {
	Cost  industry.Known[money.Price]
	Stale bool
}

// Installs answers the install cost of a job without a plan (the build planner, L03). It reads the
// SDE recipe, the workspace's facility profile and the public cost data, and writes nothing.
type Installs struct {
	store FillStore
	clock clock.Clock
}

// NewInstalls returns the read.
func NewInstalls(store FillStore, clk clock.Clock) *Installs {
	return &Installs{store: store, clock: clk}
}

// chooseProfile is the facility a job runs in. A named profile wins and must match exactly; one
// that is gone is no facility, never another profile (a figure for a facility the pilot did not
// choose would mislead). With no name, the workspace's only profile; with none or several, no
// facility.
func chooseProfile(profiles []industry.FacilityProfile, name string) *industry.FacilityProfile {
	if name != "" {
		for i := range profiles {
			if profiles[i].Name == name {
				return &profiles[i]
			}
		}
		return nil
	}
	if len(profiles) == 1 {
		return &profiles[0]
	}
	return nil
}

// Estimate is the install cost of runs of a blueprint. The facility is the profile the request
// names or, with no name, the workspace's only facility profile: with none, or with several and no
// name, the cost is unknown with no_facility_profile rather than a guess. A store that fails fails the
// call; a missing input is an unknown figure, never zero.
func (i *Installs) Estimate(ctx context.Context, ws id.Workspace, req InstallRequest) (InstallEstimate, error) {
	if req.Runs == 0 {
		return InstallEstimate{}, industry.Invalid("A job needs at least one run.")
	}
	recipe, _, ok, err := i.store.SDERecipe(ctx, req.Blueprint)
	if err != nil {
		return InstallEstimate{}, readFailure(err)
	}
	if !ok {
		return InstallEstimate{}, industry.ErrNotFound
	}
	profiles, err := i.store.Profiles(ctx, ws)
	if err != nil {
		return InstallEstimate{}, readFailure(err)
	}
	profile := chooseProfile(profiles, req.Profile)
	_, cost, err := installFigures(ctx, i.store, profile, recipe.Materials, req.Runs)
	if err != nil {
		return InstallEstimate{}, readFailure(err)
	}
	state, have, err := i.store.CostState(ctx)
	if err != nil {
		return InstallEstimate{}, readFailure(err)
	}
	stale := !have || int64(i.clock.Now())-int64(state.LoadedAt) > costStale.Milliseconds()
	return InstallEstimate{Cost: cost, Stale: stale}, nil
}
