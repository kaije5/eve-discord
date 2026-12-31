package pgstore_test

import (
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

// L03 T2: the recipes that make a product, read for the build tree.

func loadSDE(t *testing.T, r *rig, recipes ...application.SDERecipe) {
	t.Helper()
	must(t, func() error {
		_, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", recipes, r.clk.Now())
		return err
	})
}

func sde(blueprint, prod id.Type, perRun, secs uint64, mats ...industry.Material) application.SDERecipe {
	return application.SDERecipe{BlueprintType: blueprint, ProductType: prod, ProductPerRun: perRun, TimeSeconds: secs, Materials: mats}
}

func recipesFor(t *testing.T, r *rig, ws string, types ...id.Type) map[id.Type][]application.ProductRecipe {
	t.Helper()
	got, err := application.NewRecipes(r.store).RecipesFor(bg, workspace(ws), types)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRecipesForReturnsTheRecipeWithItsMaterialsAndTime(t *testing.T) {
	r := newRig(t, nil, true)
	loadSDE(t, r,
		sde(product+1, product, 2, 3600, industry.Material{Type: pyerite, Base: 10}, industry.Material{Type: tritanium, Base: 100}),
		sde(product+11, product+10, 1, 60, industry.Material{Type: tritanium, Base: 5}))
	got := recipesFor(t, r, wsA, product)
	want := map[id.Type][]application.ProductRecipe{product: {{
		BlueprintType: product + 1, ProductType: product, ProductPerRun: 2, TimeSeconds: 3600,
		// Materials come back ordered by type id whatever order they were stored in.
		Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestRecipesForAnUnknownTypeReturnsNothingForIt(t *testing.T) {
	r := newRig(t, nil, true)
	loadSDE(t, r, sde(product+1, product, 1, 60, industry.Material{Type: tritanium, Base: 1}))
	got := recipesFor(t, r, wsA, product+99, product)
	if _, ok := got[product+99]; ok || len(got) != 1 {
		t.Fatalf("an unknown type must be absent, got %+v", got)
	}
	if got := recipesFor(t, r, wsA); len(got) != 0 {
		t.Fatalf("no types asked, got %+v", got)
	}
	if got := recipesFor(t, r, wsA, product+99); len(got) != 0 {
		t.Fatalf("only unknown types asked, got %+v", got)
	}
}

func TestTwoRecipesForOneProductComeBackInBlueprintTypeOrder(t *testing.T) {
	r := newRig(t, nil, true)
	// Stored high id first, asked with a duplicate: the order is the blueprint type id, ascending.
	loadSDE(t, r,
		sde(product+7, product, 1, 60, industry.Material{Type: tritanium, Base: 9}),
		sde(product+3, product, 1, 60, industry.Material{Type: tritanium, Base: 8}))
	got := recipesFor(t, r, wsA, product, product)
	var order []id.Type
	for _, rc := range got[product] {
		order = append(order, rc.BlueprintType)
	}
	if want := []id.Type{product + 3, product + 7}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
}

func ownedBlueprint(bt id.Type, me, te uint8) industry.NewBlueprint {
	b := original()
	b.BlueprintType, b.ME, b.TE = bt, me, te
	return b
}

func TestARecipeCarriesTheBestOwnedMEAndTEOfThisWorkspaceOnly(t *testing.T) {
	r := newRig(t, nil, true)
	loadSDE(t, r,
		sde(product+1, product, 1, 60, industry.Material{Type: tritanium, Base: 100}),
		sde(product+3, product, 1, 60, industry.Material{Type: tritanium, Base: 90}),
		sde(product+5, product, 1, 60, industry.Material{Type: tritanium, Base: 80}))
	// Two owned copies of one blueprint: the higher ME wins, and TE comes from that same row.
	mustBlueprint(t, r, wsA, ownedBlueprint(product+1, 2, 20))
	mustBlueprint(t, r, wsA, ownedBlueprint(product+1, 10, 8))
	// Same ME: the higher TE wins.
	mustBlueprint(t, r, wsA, ownedBlueprint(product+3, 4, 2))
	mustBlueprint(t, r, wsA, ownedBlueprint(product+3, 4, 6))
	// Another pilot's workspace owns product+5; it must not show here.
	mustBlueprint(t, r, wsB, ownedBlueprint(product+5, 9, 9))

	got := recipesFor(t, r, wsA, product)[product]
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	want := []*application.OwnedBlueprint{{ME: 10, TE: 8}, {ME: 4, TE: 6}, nil}
	for i, w := range want {
		if !reflect.DeepEqual(got[i].Owned, w) {
			t.Fatalf("recipe %d owned %+v, want %+v", got[i].BlueprintType, got[i].Owned, w)
		}
	}
	if b := recipesFor(t, r, wsB, product)[product]; b[2].Owned == nil || b[2].Owned.ME != 9 || b[0].Owned != nil {
		t.Fatalf("the other workspace sees %+v", b)
	}
}

// Owner decision after T2: a copy with no runs left cannot build, so it is not owned. An original
// has no run count and always counts.
func TestASpentBlueprintCopyIsNotOwnedButAnOriginalAndACopyWithRunsAre(t *testing.T) {
	r := newRig(t, nil, true)
	loadSDE(t, r,
		sde(product+1, product, 1, 60, industry.Material{Type: tritanium, Base: 100}),
		sde(product+3, product, 1, 60, industry.Material{Type: tritanium, Base: 90}),
		sde(product+5, product, 1, 60, industry.Material{Type: tritanium, Base: 80}),
		sde(product+7, product, 1, 60, industry.Material{Type: tritanium, Base: 70}))
	// The service refuses to add a copy with no runs; a copy spends its last run later, so the
	// test creates it with one run and spends it in the row.
	bpCopy := func(bt id.Type, me, te uint8, runs uint64) industry.NewBlueprint {
		b := copyWith(runs)
		b.BlueprintType, b.ME, b.TE = bt, me, te
		return b
	}
	// Only a spent copy: not owned.
	mustBlueprint(t, r, wsA, bpCopy(product+1, 10, 20, 1))
	// A spent copy with a better ME beside a copy with runs: the copy with runs wins.
	mustBlueprint(t, r, wsA, bpCopy(product+3, 10, 20, 1))
	r.exec(`UPDATE industry_blueprints SET runs_remaining = 0 WHERE workspace_id = $1 AND me_level = 10`, wsA)
	mustBlueprint(t, r, wsA, bpCopy(product+3, 3, 4, 1))
	// An original always counts.
	mustBlueprint(t, r, wsA, ownedBlueprint(product+5, 1, 2))
	// product+7 has nothing.
	got := recipesFor(t, r, wsA, product)[product]
	want := []*application.OwnedBlueprint{nil, {ME: 3, TE: 4}, {ME: 1, TE: 2}, nil}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		if !reflect.DeepEqual(got[i].Owned, w) {
			t.Fatalf("recipe %d owned %+v, want %+v", got[i].BlueprintType, got[i].Owned, w)
		}
	}
}
