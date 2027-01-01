package app

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Compile-time proof that the industry reads of the profit finder (L04, ADR 0047) fit the ports
// planning declared.
var (
	_ planapp.OwnedRecipes = profitRecipes{}
	_ planapp.Selling      = profitSelling{}
	_ feeReader            = (*indapp.Selling)(nil)
)

// profitRecipes gives the finder industry's owned blueprints and, for a watchlist product, the
// recipes whether or not the pilot owns them. A read that fails fails the call: it never reads as
// "no blueprints".
type profitRecipes struct {
	c *indapp.Candidates
	r planapp.Recipes
}

func (p profitRecipes) Candidates(ctx context.Context, ws id.Workspace, limit int) ([]planapp.Candidate, error) {
	got, err := p.c.List(ctx, ws, limit)
	if err != nil {
		return nil, err
	}
	out := make([]planapp.Candidate, len(got))
	for i, c := range got {
		rec := domain.Recipe{
			Blueprint: c.BlueprintType, ProductPerRun: c.ProductPerRun, TimeSeconds: c.BaseSeconds,
			Owned: &domain.OwnedBlueprint{ME: c.ME, TE: c.TE},
		}
		for _, m := range c.Materials {
			rec.Materials = append(rec.Materials, domain.Material{TypeID: m.Type, Base: m.Base})
		}
		cand := planapp.Candidate{
			Character: c.Character, ItemID: c.ItemID, Product: c.ProductType, Recipe: rec,
			CommittedRuns: c.CommittedRuns, Stale: c.Freshness.Stale,
		}
		if c.RunsRemaining != nil {
			cand.RunsLeft = *c.RunsRemaining
		} else {
			cand.Unlimited = true
		}
		out[i] = cand
	}
	return out, nil
}

func (p profitRecipes) ForProducts(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error) {
	return p.r.RecipesFor(ctx, ws, types)
}

// feeReader is the part of industry's selling read the adapter needs.
type feeReader interface {
	Rates(ctx context.Context, ws id.Workspace, ch id.Character) (kindustry.CharacterFees, error)
}

// profitSelling gives the finder a character's sale fees in planning's words. Unknown rates carry
// their reason and no number.
type profitSelling struct{ s feeReader }

func (p profitSelling) Rates(ctx context.Context, ws id.Workspace, ch id.Character) (planapp.FeeRates, error) {
	got, err := p.s.Rates(ctx, ws, ch)
	if err != nil {
		return planapp.FeeRates{}, err
	}
	if got.Rates.IsKnown() {
		return planapp.FeeRates{Known: true, SalesTaxBP: got.Rates.Value.SalesTaxBP, BrokerFeeBP: got.Rates.Value.BrokerFeeBP, Stale: got.Freshness.Stale}, nil
	}
	out := planapp.FeeRates{Reason: planapp.FeeNoSkills, Stale: got.Freshness.Stale}
	for _, r := range got.Rates.Reasons {
		if r.Kind == kindustry.StaleSkills {
			out.Reason = planapp.FeeStaleSkills
		}
	}
	return out, nil
}
