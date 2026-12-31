package domain_test

import (
	"errors"
	"math/bits"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/planning-tree/expansion.json -------------------------------------------------

type recipeJSON struct {
	Product   uint32 `json:"product"`
	Blueprint uint32 `json:"blueprint"`
	PerRun    uint64 `json:"per_run"`
	Seconds   uint64 `json:"seconds"`
	Owned     *struct {
		ME uint8 `json:"me"`
		TE uint8 `json:"te"`
	} `json:"owned"`
	Materials [][2]uint64 `json:"materials"`
}

type expansionFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Limits     struct {
		MaxDepth      int    `json:"max_depth"`
		MaxNodes      int    `json:"max_nodes"`
		MaxBuildNodes int    `json:"max_build_nodes"`
		MaxInputs     int    `json:"max_inputs"`
		MaxQuantity   uint64 `json:"max_quantity"`
	} `json:"limits"`
	Expand []struct {
		Name     string       `json:"name"`
		Root     uint32       `json:"root"`
		Units    uint64       `json:"units"`
		BuildAll bool         `json:"build_all"`
		Build    []uint32     `json:"build"`
		Recipes  []recipeJSON `json:"recipes"`
		Generate []struct {
			Fan *struct {
				Product   uint32 `json:"product"`
				First     uint32 `json:"first"`
				Count     uint32 `json:"count"`
				EachNeeds uint32 `json:"each_needs"`
			} `json:"fan"`
			Chain *struct {
				First  uint32 `json:"first"`
				Length uint32 `json:"length"`
			} `json:"chain"`
		} `json:"generate"`
		Expected struct {
			Nodes []struct {
				Type      uint32      `json:"type"`
				Depth     int         `json:"depth"`
				Quantity  uint64      `json:"quantity"`
				Mode      string      `json:"mode"`
				Reason    string      `json:"reason"`
				Buildable bool        `json:"buildable"`
				Blueprint uint32      `json:"blueprint"`
				Runs      uint64      `json:"runs"`
				Surplus   uint64      `json:"surplus"`
				Inputs    [][2]uint64 `json:"inputs"`
			} `json:"nodes"`
			Summary *struct {
				Nodes    int `json:"nodes"`
				Built    int `json:"built"`
				MaxDepth int `json:"max_depth"`
			} `json:"summary"`
			Error *struct {
				Kind  string `json:"kind"`
				Limit string `json:"limit"`
				Type  uint32 `json:"type"`
			} `json:"error"`
		} `json:"expected"`
	} `json:"expand"`
}

// standInNeed is a stand-in for industry's exact material rule so the cases can be read by hand:
// ceil(base * runs * (100 - me) / 100). It reports ErrTooLarge instead of wrapping.
func standInNeed(base, runs uint64, me uint8) (uint64, error) {
	hi, lo := bits.Mul64(base, runs)
	if hi != 0 {
		return 0, domain.ErrTooLarge
	}
	hi, lo = bits.Mul64(lo, uint64(100-me))
	if hi != 0 {
		return 0, domain.ErrTooLarge
	}
	return lo/100 + b2u(lo%100 != 0), nil
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

func toRecipe(r recipeJSON) domain.Recipe {
	out := domain.Recipe{Blueprint: id.Type(r.Blueprint), ProductPerRun: r.PerRun, TimeSeconds: r.Seconds}
	if r.Owned != nil {
		out.Owned = &domain.OwnedBlueprint{ME: r.Owned.ME, TE: r.Owned.TE}
	}
	for _, m := range r.Materials {
		out.Materials = append(out.Materials, domain.Material{TypeID: id.Type(m[0]), Base: m[1]})
	}
	return out
}

func owned(bp, product, per uint32, mats ...uint32) (id.Type, domain.Recipe) {
	r := domain.Recipe{Blueprint: id.Type(bp), ProductPerRun: uint64(per), TimeSeconds: 60, Owned: &domain.OwnedBlueprint{}}
	for _, m := range mats {
		r.Materials = append(r.Materials, domain.Material{TypeID: id.Type(m), Base: 1})
	}
	return id.Type(product), r
}

func loadExpansion(t *testing.T) expansionFile {
	t.Helper()
	var f expansionFile
	cases.Load(t, "cases/planning-tree/expansion.json", &f)
	if f.Capability != "planning.tree.expansion" || f.Version != 1 {
		t.Fatalf("unexpected case file %s v%d", f.Capability, f.Version)
	}
	return f
}

func TestTheLimitsAreTheOnesTheCaseFileStates(t *testing.T) {
	l := loadExpansion(t).Limits
	if domain.MaxDepth != l.MaxDepth || domain.MaxNodes != l.MaxNodes || domain.MaxBuildNodes != l.MaxBuildNodes ||
		domain.MaxInputs != l.MaxInputs || domain.MaxQuantity != l.MaxQuantity {
		t.Fatalf("limits %d %d %d %d %d, case file %+v", domain.MaxDepth, domain.MaxNodes, domain.MaxBuildNodes,
			domain.MaxInputs, uint64(domain.MaxQuantity), l)
	}
}

func TestExpansionCases(t *testing.T) {
	for _, c := range loadExpansion(t).Expand {
		t.Run(c.Name, func(t *testing.T) {
			recipes := map[id.Type][]domain.Recipe{}
			add := func(product id.Type, r domain.Recipe) { recipes[product] = append(recipes[product], r) }
			for _, r := range c.Recipes {
				add(id.Type(r.Product), toRecipe(r))
			}
			for _, g := range c.Generate {
				if f := g.Fan; f != nil {
					mats := make([]uint32, 0, f.Count)
					for i := uint32(0); i < f.Count; i++ {
						mats = append(mats, f.First+i)
						if f.EachNeeds != 0 {
							p, r := owned(5000+f.First+i, f.First+i, 1, f.EachNeeds)
							add(p, r)
						}
					}
					p, r := owned(5000+f.Product, f.Product, 1, mats...)
					add(p, r)
				}
				if ch := g.Chain; ch != nil {
					for i := uint32(0); i+1 < ch.Length; i++ {
						p, r := owned(5000+ch.First+i, ch.First+i, 1, ch.First+i+1)
						add(p, r)
					}
				}
			}
			build := map[id.Type]bool{}
			for _, b := range c.Build {
				build[id.Type(b)] = true
			}
			tree, err := domain.Expand(domain.ExpandInput{Root: id.Type(c.Root), Units: c.Units, Recipes: recipes,
				Need: standInNeed, BuildAll: c.BuildAll, Build: build})

			if want := c.Expected.Error; want != nil {
				if err == nil {
					t.Fatalf("no error, want %+v", want)
				}
				var te *domain.TreeError
				if !errors.As(err, &te) {
					t.Fatalf("error %v is not a *TreeError", err)
				}
				kinds := map[string]error{"cycle": domain.ErrTreeCycle, "limit": domain.ErrTreeLimit,
					"too_large": domain.ErrTooLarge, "invalid": domain.ErrInvalidTree}
				if !errors.Is(err, kinds[want.Kind]) {
					t.Fatalf("error %v is not of kind %s", err, want.Kind)
				}
				if te.Type != id.Type(want.Type) || (want.Limit != "" && string(te.Limit) != want.Limit) {
					t.Fatalf("error names limit %q type %d, want limit %q type %d", te.Limit, te.Type, want.Limit, want.Type)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s := c.Expected.Summary; s != nil {
				built, deepest := 0, 0
				for _, n := range tree.Nodes {
					if n.Mode == domain.ModeBuild {
						built++
					}
					if n.Depth > deepest {
						deepest = n.Depth
					}
				}
				if len(tree.Nodes) != s.Nodes || built != s.Built || deepest != s.MaxDepth {
					t.Fatalf("%d nodes, %d built, depth %d; want %+v", len(tree.Nodes), built, deepest, *s)
				}
				return
			}
			if len(tree.Nodes) != len(c.Expected.Nodes) {
				t.Fatalf("%d nodes, want %d: %+v", len(tree.Nodes), len(c.Expected.Nodes), tree.Nodes)
			}
			for i, w := range c.Expected.Nodes {
				n := tree.Nodes[i]
				if n.Type != id.Type(w.Type) || n.Depth != w.Depth || n.Quantity != w.Quantity || string(n.Mode) != w.Mode ||
					string(n.Reason) != w.Reason || n.Buildable != w.Buildable || n.Runs != w.Runs || n.Surplus != w.Surplus {
					t.Errorf("node %d: got %+v, want %+v", i, n, w)
				}
				var bp id.Type
				if n.Recipe != nil {
					bp = n.Recipe.Blueprint
				}
				if bp != id.Type(w.Blueprint) {
					t.Errorf("node %d (type %d): blueprint %d, want %d", i, w.Type, bp, w.Blueprint)
				}
				if len(n.Inputs) != len(w.Inputs) {
					t.Errorf("node %d (type %d): inputs %+v, want %v", i, w.Type, n.Inputs, w.Inputs)
					continue
				}
				for j, in := range w.Inputs {
					if n.Inputs[j].Type != id.Type(in[0]) || n.Inputs[j].Need != in[1] {
						t.Errorf("node %d input %d: got %+v, want %v", i, j, n.Inputs[j], in)
					}
				}
			}
		})
	}
}
