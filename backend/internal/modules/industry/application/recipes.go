package application

import (
	"context"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
)

// ProductRecipe is one SDE manufacturing recipe that makes a product, as the build tree reads it.
// Materials are the base quantities per run, before any efficiency reduction, ordered by type id.
type ProductRecipe struct {
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	TimeSeconds   uint64
	Materials     []industry.Material
	// Owned is the best blueprint of this recipe the pilot holds, or nil when none is held.
	Owned *OwnedBlueprint
}

// OwnedBlueprint is the efficiency of the best owned blueprint of one recipe: the highest ME, and
// among equal ME the highest TE. Both numbers come from the same stored blueprint. An original
// always counts; a copy counts only while it has runs left, because a spent copy cannot build.
type OwnedBlueprint struct {
	ME, TE uint8
}

// RecipeSource is what RecipesFor needs from storage. The consumer owns this interface; the
// PostgreSQL store implements it.
type RecipeSource interface {
	// RecipesByProduct returns, for each asked product that has any recipe, its recipes read from
	// one snapshot. A product with none is absent from the map.
	RecipesByProduct(ctx context.Context, ws id.Workspace, products []id.Type) (map[id.Type][]ProductRecipe, error)
}

// Recipes answers which recipes make a product.
type Recipes struct{ src RecipeSource }

// NewRecipes returns the lookup.
func NewRecipes(src RecipeSource) *Recipes { return &Recipes{src: src} }

// RecipesFor returns the recipes of every asked type that has one. A type nobody makes is absent,
// never an empty entry. Repeated types are asked once. Recipes of one product are ordered by
// blueprint type id, so two calls on the same data agree.
func (r *Recipes) RecipesFor(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]ProductRecipe, error) {
	seen := make(map[id.Type]bool, len(types))
	var asked []id.Type
	for _, t := range types {
		if !seen[t] {
			seen[t] = true
			asked = append(asked, t)
		}
	}
	if len(asked) == 0 {
		return map[id.Type][]ProductRecipe{}, nil
	}
	got, err := r.src.RecipesByProduct(ctx, ws, asked)
	if err != nil {
		return nil, storeFailure(err)
	}
	for _, list := range got {
		sort.Slice(list, func(i, j int) bool { return list[i].BlueprintType < list[j].BlueprintType })
	}
	return got, nil
}
