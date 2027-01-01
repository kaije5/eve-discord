package application

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// candidate is one product the finder may evaluate, with the blueprint behind it.
type candidate struct {
	product   id.Type
	recipe    domain.Recipe // Owned always set: the pilot's ME and TE, or the assumed ones
	owned     bool
	watched   bool
	character id.Character // zero for a blueprint nobody owns
	itemID    uint64
	unlimited bool
	runsLeft  uint64
	committed uint64
	// stale says the owner's blueprint list was last synced longer ago than its limit.
	stale bool
	// blocked is why the batch cannot be priced at all: no recipe, no runs left, a batch too large.
	blocked domain.Reason
	runs    uint64
	units   uint64
}

// overRow is a candidate left out by a limit.
type overRow struct {
	cand  candidate
	limit string
}

// profitPlan is the result of choosing what to evaluate: the candidates in evaluation order, those left
// out and the markets the chosen ones need.
type profitPlan struct {
	chosen []candidate
	over   []overRow
	// types are the distinct products and materials of the evaluable chosen candidates, sorted.
	types []id.Type
	// markets is the distinct (region, type) pairs they need at the settings' hubs.
	markets int
	// owners are the characters that own a manufacturing blueprint, ascending. They do not depend on
	// the limits, so a list and a detail read name the same default character.
	owners []id.Character
}

// better says whether blueprint a beats b for one product: the best ME, then the best TE, then the
// lower item id, then the lower character id (design 4.1).
func better(a, b candidate) bool {
	if a.recipe.Owned.ME != b.recipe.Owned.ME {
		return a.recipe.Owned.ME > b.recipe.Owned.ME
	}
	if a.recipe.Owned.TE != b.recipe.Owned.TE {
		return a.recipe.Owned.TE > b.recipe.Owned.TE
	}
	if a.itemID != b.itemID {
		return a.itemID < b.itemID
	}
	return a.character.Get() < b.character.Get()
}

// plan chooses the candidates in the order of design 4.1 (the watchlist first, then owned blueprints
// by blueprint type id) and stops at the limits of 4.10: a hundred products and six hundred
// region-item markets. The order is deterministic, and what does not fit is reported, not dropped.
func (p *Profit) plan(ctx context.Context, ws id.Workspace, set ProfitSettings) (profitPlan, error) {
	if len(set.Hubs) == 0 {
		return profitPlan{}, nil
	}
	hidden, err := p.d.Store.ProfitHidden(ctx, ws)
	if err != nil {
		return profitPlan{}, err
	}
	watch, err := p.d.Store.ProfitWatch(ctx, ws)
	if err != nil {
		return profitPlan{}, err
	}
	got, err := p.d.Recipes.Candidates(ctx, ws, maxCandidateRead)
	if err != nil {
		return profitPlan{}, treeFailure(err)
	}
	byProduct := map[id.Type]candidate{}
	var owners []id.Character
	for _, c := range got {
		if c.Character != (id.Character{}) && !slices.Contains(owners, c.Character) {
			owners = append(owners, c.Character)
		}
		if slices.Contains(hidden, c.Recipe.Blueprint) || c.Recipe.Owned == nil {
			continue
		}
		cand := candidate{product: c.Product, recipe: c.Recipe, owned: true, character: c.Character, itemID: c.ItemID,
			unlimited: c.Unlimited, runsLeft: c.RunsLeft, committed: c.CommittedRuns, stale: c.Stale}
		if cur, ok := byProduct[c.Product]; !ok || better(cand, cur) {
			byProduct[c.Product] = cand
		}
	}
	var unowned []id.Type
	for _, w := range watch {
		if _, ok := byProduct[w.Product]; !ok {
			unowned = append(unowned, w.Product)
		}
	}
	var recipes map[id.Type][]domain.Recipe
	if len(unowned) > 0 {
		if recipes, err = p.d.Recipes.ForProducts(ctx, ws, unowned); err != nil {
			return profitPlan{}, treeFailure(err)
		}
	}
	var ordered []candidate
	taken := map[id.Type]bool{}
	for _, w := range watch {
		if c, ok := byProduct[w.Product]; ok {
			c.watched = true
			ordered = append(ordered, c)
		} else {
			c := candidate{product: w.Product, watched: true, recipe: domain.Recipe{Owned: &domain.OwnedBlueprint{ME: w.AssumedME, TE: w.AssumedTE}}, unlimited: true}
			if rs := recipes[w.Product]; len(rs) > 0 {
				best := slices.MinFunc(rs, func(a, b domain.Recipe) int { return int(a.Blueprint) - int(b.Blueprint) })
				c.recipe = best
				c.recipe.Owned = &domain.OwnedBlueprint{ME: w.AssumedME, TE: w.AssumedTE}
			} else {
				c.blocked = domain.ReasonNoRecipe
			}
			ordered = append(ordered, c)
		}
		taken[w.Product] = true
	}
	var rest []candidate
	for product, c := range byProduct {
		if !taken[product] {
			rest = append(rest, c)
		}
	}
	sort.Slice(rest, func(i, j int) bool {
		if rest[i].recipe.Blueprint != rest[j].recipe.Blueprint {
			return rest[i].recipe.Blueprint < rest[j].recipe.Blueprint
		}
		return rest[i].product < rest[j].product
	})
	ordered = append(ordered, rest...)

	for i := range ordered {
		if err := p.batch(&ordered[i], set); err != nil {
			return profitPlan{}, err
		}
	}

	regions, err := p.d.Markets.Regions(ctx, set.Hubs)
	if err != nil {
		return profitPlan{}, treeFailure(err)
	}
	regionSet := map[id.Region]struct{}{}
	for _, r := range regions {
		regionSet[r] = struct{}{}
	}
	slices.SortFunc(owners, func(a, b id.Character) int { return cmp.Compare(a.Get(), b.Get()) })
	out := profitPlan{owners: owners}
	typeSet := map[id.Type]struct{}{}
	limit := ""
	for _, c := range ordered {
		if limit == "" && len(out.chosen) >= MaxProfitProducts {
			limit = LimitProducts
		}
		var fresh []id.Type
		if limit == "" && c.blocked == "" {
			for _, t := range candidateTypes(c) {
				if _, ok := typeSet[t]; !ok {
					fresh = append(fresh, t)
				}
			}
			if (len(typeSet)+len(fresh))*len(regionSet) > MaxProfitMarkets {
				limit = LimitMarkets
			}
		}
		if limit != "" {
			out.over = append(out.over, overRow{cand: c, limit: limit})
			continue
		}
		for _, t := range fresh {
			typeSet[t] = struct{}{}
		}
		out.chosen = append(out.chosen, c)
	}
	for t := range typeSet {
		out.types = append(out.types, t)
	}
	slices.Sort(out.types)
	out.markets = len(typeSet) * len(regionSet)
	return out, nil
}

// batch sets the runs and units of a candidate, or says why it has no batch.
func (p *Profit) batch(c *candidate, set ProfitSettings) error {
	if c.blocked != "" {
		return nil
	}
	avail := money.Unknown[uint64]()
	if !c.unlimited {
		avail = money.Known(domain.AvailableRuns(c.runsLeft, c.committed))
	}
	runs, err := domain.BatchRuns(set.BatchRuns, avail)
	switch {
	case errors.Is(err, domain.ErrNoBlueprintRuns):
		c.blocked = domain.ReasonNoBlueprintRuns
		return nil
	case err != nil:
		return invalid("The saved batch runs are out of range; save the settings again.")
	}
	units, err := domain.BatchUnits(runs, c.recipe.ProductPerRun)
	switch {
	case errors.Is(err, domain.ErrTooLarge):
		c.blocked = domain.ReasonTooLarge
		return nil
	case err != nil:
		c.blocked = domain.ReasonNoRecipe
		return nil
	}
	c.runs, c.units = runs, units
	return nil
}

// candidateTypes are the product and the materials of a candidate: the markets it needs.
func candidateTypes(c candidate) []id.Type {
	out := []id.Type{c.product}
	for _, m := range c.recipe.Materials {
		if !slices.Contains(out, m.TypeID) {
			out = append(out, m.TypeID)
		}
	}
	return out
}
