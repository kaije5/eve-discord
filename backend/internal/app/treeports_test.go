package app

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func TestTheTreeUsesIndustrysMaterialRuleAndItsLimitsBecomeTooLarge(t *testing.T) {
	got, err := treeMaterials{}.Need(100, 1, 10)
	if err != nil || got != 90 {
		t.Fatalf("100 at ME 10 for one run is 90: %d %v", got, err)
	}
	if _, err := (treeMaterials{}).Need(1<<62, 1, 0); !errors.Is(err, domain.ErrTooLarge) {
		t.Fatalf("a base outside industry's range must be too large, not a wrapped number: %v", err)
	}
	if _, err := (treeMaterials{}).Need(5, 1<<40, 0); !errors.Is(err, domain.ErrTooLarge) {
		t.Fatalf("too many runs: %v", err)
	}
}

type recipeSource map[id.Type][]indapp.ProductRecipe

func (s recipeSource) RecipesByProduct(_ context.Context, _ id.Workspace, products []id.Type) (map[id.Type][]indapp.ProductRecipe, error) {
	out := map[id.Type][]indapp.ProductRecipe{}
	for _, p := range products {
		if r, ok := s[p]; ok {
			out[p] = r
		}
	}
	return out, nil
}

func TestIndustrysRecipesReachPlanningWithTheOwnedBlueprint(t *testing.T) {
	src := recipeSource{5000: {{BlueprintType: 9000, ProductType: 5000, ProductPerRun: 2, TimeSeconds: 600,
		Materials: []kindustry.Material{{Type: 34, Base: 7}}, Owned: &indapp.OwnedBlueprint{ME: 8, TE: 6}},
		{BlueprintType: 9001, ProductType: 5000, ProductPerRun: 1, TimeSeconds: 90}}}
	got, err := treeRecipes{indapp.NewRecipes(src)}.RecipesFor(context.Background(), id.Workspace{}, []id.Type{5000, 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[5000]) != 2 {
		t.Fatalf("a type nobody makes is absent: %+v", got)
	}
	r := got[5000][0]
	if r.Blueprint != 9000 || r.ProductPerRun != 2 || r.TimeSeconds != 600 || len(r.Materials) != 1 || r.Materials[0].TypeID != 34 || r.Materials[0].Base != 7 ||
		r.Owned == nil || r.Owned.ME != 8 || r.Owned.TE != 6 {
		t.Fatalf("recipe: %+v", r)
	}
	if got[5000][1].Owned != nil {
		t.Fatal("an unowned blueprint stays unowned")
	}
}

func TestFreeStockGroupsKeepTheirKeyAndUnits(t *testing.T) {
	key := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 60_000_004, TypeID: 34}
	got := freeGroups(map[id.Type][]invapp.FreeGroup{34: {{Key: key, Free: 12}}})
	if len(got[34]) != 1 || got[34][0].Key != key || got[34][0].Free != 12 {
		t.Fatalf("%+v", got)
	}
}
