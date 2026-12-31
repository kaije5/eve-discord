package domain_test

import (
	"errors"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// With the fourth amount, a line of any policy still splits into amounts that add up to its need.
func TestTheFourAmountsAlwaysAddUpToTheNeed(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		need := rapid.Uint64Range(1, 10_000).Draw(t, "need")
		stock := rapid.Uint64Range(0, 10_000).Draw(t, "stock")
		pol := rapid.SampledFrom([]domain.Policy{domain.Buy, domain.Wait, domain.Build}).Draw(t, "policy")
		pools := domain.NewPools()
		pools.Stock[key(7, 10)] = stock
		pools.Forecast[10] = &domain.Forecast{Amount: rapid.Uint64Range(0, 10_000).Draw(t, "forecast")}
		p := domain.Partition(pools, domain.GoalInput{ID: "g", Source: character, LocationID: 7, Lines: []domain.LineInput{{
			LineNo: 1, TypeID: 10, Quantity: need, Policy: pol,
			Received:       rapid.Uint64Range(0, 10_000).Draw(t, "received"),
			ReservedByPlan: rapid.Uint64Range(0, 10_000).Draw(t, "reserved"),
			Blocked:        rapid.Bool().Draw(t, "blocked")}}})[0]
		if p.NeededNow+p.ExpectedLocally+p.StillToBuy+p.ToBuild != need {
			t.Fatalf("%+v does not add up to %d", p, need)
		}
		if pol != domain.Build && p.ToBuild != 0 {
			t.Fatalf("a %s line has to_build %d", pol, p.ToBuild)
		}
		if pol == domain.Build && (p.ExpectedLocally != 0 || p.StillToBuy != 0) {
			t.Fatalf("a build line has %+v", p)
		}
		if pools.Stock[key(7, 10)] > stock {
			t.Fatal("the stock pool grew")
		}
	})
}

// randomRecipes draws a layered recipe set: type i may only need types above i, so it is acyclic.
func randomRecipes(t *rapid.T, n int) map[id.Type][]domain.Recipe {
	out := map[id.Type][]domain.Recipe{}
	for i := 1; i < n; i++ {
		var mats []domain.Material
		for _, j := range rapid.SliceOfNDistinct(rapid.IntRange(i+1, n), 1, 4, rapid.ID[int]).Draw(t, "inputs") {
			mats = append(mats, domain.Material{TypeID: id.Type(j), Base: rapid.Uint64Range(1, 5).Draw(t, "base")})
		}
		out[id.Type(i)] = []domain.Recipe{{Blueprint: id.Type(9000 + i), ProductPerRun: rapid.Uint64Range(1, 4).Draw(t, "per run"),
			Materials: mats, Owned: &domain.OwnedBlueprint{ME: rapid.Uint8Range(0, 10).Draw(t, "me")}}}
	}
	return out
}

func quantities(tr domain.Tree) map[id.Type]uint64 {
	m := map[id.Type]uint64{}
	for _, n := range tr.Nodes {
		m[n.Type] = n.Quantity
	}
	return m
}

// The demand on a part is the sum of what every parent needs of it, and the order in which a recipe
// lists its materials changes nothing.
func TestSharedPartsSumTheirDemandWhateverTheOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(2, 12).Draw(t, "types")
		recipes := randomRecipes(t, n)
		units := rapid.Uint64Range(1, 1000).Draw(t, "units")
		in := domain.ExpandInput{Root: 1, Units: units, Recipes: recipes, Need: standInNeed, BuildAll: true}
		tree, err := domain.Expand(in)
		if err != nil {
			var te *domain.TreeError
			if !errors.As(err, &te) || !errors.Is(err, domain.ErrTreeLimit) {
				t.Fatalf("unexpected error %v", err)
			}
			t.Skip("over a limit")
		}
		want := map[id.Type]uint64{1: units}
		for _, node := range tree.Nodes {
			for _, input := range node.Inputs {
				want[input.Type] += input.Need
			}
		}
		for _, node := range tree.Nodes {
			if node.Quantity != want[node.Type] {
				t.Fatalf("type %d: quantity %d, the parents need %d", node.Type, node.Quantity, want[node.Type])
			}
			if node.Mode == domain.ModeBuild && node.Runs*node.Recipe.ProductPerRun != node.Quantity+node.Surplus {
				t.Fatalf("type %d: runs %d x %d is not %d + surplus %d", node.Type, node.Runs, node.Recipe.ProductPerRun, node.Quantity, node.Surplus)
			}
		}
		// Shuffle every recipe's materials and expand again.
		shuffled := map[id.Type][]domain.Recipe{}
		for p, rs := range recipes {
			r := rs[0]
			perm := rapid.Permutation(r.Materials).Draw(t, "perm")
			r.Materials = perm
			shuffled[p] = []domain.Recipe{r}
		}
		in.Recipes = shuffled
		again, err := domain.Expand(in)
		if err != nil {
			if errors.Is(err, domain.ErrTreeLimit) {
				t.Skip("over a limit in the other order")
			}
			t.Fatal(err)
		}
		a, b := quantities(tree), quantities(again)
		if len(a) != len(b) {
			t.Fatalf("%d nodes, then %d", len(a), len(b))
		}
		for k, v := range a {
			if b[k] != v {
				t.Fatalf("type %d: %d, then %d", k, v, b[k])
			}
		}
	})
}

// A parent is created after every child it needs, so it never claims stock a child needs.
func TestLeavesComeFirstInTheBuildOrder(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		recipes := randomRecipes(t, rapid.IntRange(2, 12).Draw(t, "types"))
		tree, err := domain.Expand(domain.ExpandInput{Root: 1, Units: 3, Recipes: recipes, Need: standInNeed, BuildAll: true})
		if err != nil {
			t.Skip("over a limit")
		}
		pos := map[id.Type]int{}
		order := tree.BuildOrder()
		for i, ty := range order {
			pos[ty] = i
		}
		if len(order) == 0 || order[len(order)-1] != 1 {
			t.Fatalf("the root is not built last: %v", order)
		}
		for _, node := range tree.Nodes {
			if node.Mode != domain.ModeBuild {
				continue
			}
			for _, in := range node.Inputs {
				if c, ok := pos[in.Type]; ok && c > pos[node.Type] {
					t.Fatalf("type %d is created before its input %d", node.Type, in.Type)
				}
			}
		}
	})
}

// Whatever the sizes, a quantity never wraps: the result is an error or every node is in bounds.
func TestQuantitiesNeverWrap(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		big := rapid.Uint64Range(1, 1<<40)
		recipes := map[id.Type][]domain.Recipe{}
		for i := 1; i <= 3; i++ {
			recipes[id.Type(i)] = []domain.Recipe{{Blueprint: id.Type(9000 + i), ProductPerRun: rapid.Uint64Range(1, 5).Draw(t, "per run"),
				Materials: []domain.Material{{TypeID: id.Type(i + 1), Base: big.Draw(t, "base")}, {TypeID: 9, Base: big.Draw(t, "base")}},
				Owned:     &domain.OwnedBlueprint{ME: rapid.Uint8Range(0, 10).Draw(t, "me")}}}
		}
		tree, err := domain.Expand(domain.ExpandInput{Root: 1, Units: rapid.Uint64Range(1, 1<<33).Draw(t, "units"),
			Recipes: recipes, Need: standInNeed, BuildAll: true})
		if err != nil {
			if !errors.Is(err, domain.ErrTooLarge) {
				t.Fatalf("unexpected error %v", err)
			}
			return
		}
		for _, n := range tree.Nodes {
			if n.Quantity > domain.MaxQuantity || n.Quantity == 0 {
				t.Fatalf("type %d has quantity %d", n.Type, n.Quantity)
			}
		}
	})
}

// A loop is found however it is reached: an edge from a built part back to an ancestor fails the
// whole expansion.
func TestAnEdgeBackToAnAncestorIsAlwaysALoop(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(2, 10).Draw(t, "types")
		recipes := randomRecipes(t, n)
		from := rapid.IntRange(2, n).Draw(t, "from")
		// Chain 1 -> 2 -> ... -> from so that "from" is certainly below the root, then close it.
		for i := 1; i < from; i++ {
			r := recipes[id.Type(i)][0]
			r.Materials = append([]domain.Material{{TypeID: id.Type(i + 1), Base: 1}}, r.Materials...)
			recipes[id.Type(i)] = []domain.Recipe{r}
		}
		back := id.Type(rapid.IntRange(1, from-1).Draw(t, "back"))
		r := domain.Recipe{Blueprint: 9100, ProductPerRun: 1, Owned: &domain.OwnedBlueprint{}, Materials: []domain.Material{{TypeID: back, Base: 1}}}
		recipes[id.Type(from)] = []domain.Recipe{r}
		_, err := domain.Expand(domain.ExpandInput{Root: 1, Units: 1, Recipes: recipes, Need: standInNeed, BuildAll: true})
		if !errors.Is(err, domain.ErrTreeCycle) {
			t.Fatalf("got %v, want a loop", err)
		}
	})
}
