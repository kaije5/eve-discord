package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Invented ids with the shape of a real chain; none is SDE data.
const (
	hull      = id.Type(5_000)
	component = id.Type(5_100)
	shared    = id.Type(35) // used by the hull and by the component: one node, summed demand
	mineral   = id.Type(34)
	rareBit   = id.Type(5_200) // has no recipe: a purchase leaf
	extra     = id.Type(6_000) // only the component needs it

	hubA = uint64(60_003_760)
	hubB = uint64(60_008_494)
)

// ---- fakes of the ports the tree reads

type recipes struct {
	mu   sync.Mutex
	by   map[id.Type][]domain.Recipe
	down error
	asks int
}

func (r *recipes) RecipesFor(_ context.Context, _ id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asks++
	if r.down != nil {
		return nil, r.down
	}
	out := map[id.Type][]domain.Recipe{}
	for _, t := range types {
		if rs, ok := r.by[t]; ok {
			out[t] = rs
		}
	}
	return out, nil
}

// need is base x runs: the rig keeps the efficiency rule out of planning's tests on purpose.
type need struct{}

func (need) Need(base, runs uint64, _ uint8) (uint64, error) {
	if base != 0 && runs > (1<<62)/base {
		return 0, domain.ErrTooLarge
	}
	return base * runs, nil
}

type groups struct {
	mu   sync.Mutex
	free map[id.Type][]application.FreeGroup
	down error
}

func (g *groups) set(t id.Type, gs ...application.FreeGroup) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.free[t] = gs
}

func (g *groups) FreeByType(_ context.Context, _ actor.Actor, types []id.Type) (map[id.Type][]application.FreeGroup, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.down != nil {
		return nil, g.down
	}
	out := map[id.Type][]application.FreeGroup{}
	for _, t := range types {
		if gs := g.free[t]; len(gs) > 0 {
			out[t] = append([]application.FreeGroup(nil), gs...)
		}
	}
	return out, nil
}

type hubs struct {
	mu      sync.Mutex
	quotes  map[[2]uint64]market.DepthQuote
	held    map[string][]id.Type
	holdHub map[string][]uint64
	holds   int
	down    error
}

func (h *hubs) Ladder(_ context.Context, station uint64, t id.Type) (market.DepthQuote, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.down != nil {
		return market.DepthQuote{}, h.down
	}
	if q, ok := h.quotes[[2]uint64{station, uint64(t)}]; ok {
		return q, nil
	}
	return market.NoPrices(market.NotCollected), nil
}

func (h *hubs) HoldTree(_ context.Context, tree string, hubIDs []uint64, types []id.Type) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holds++
	h.held[tree] = append([]id.Type(nil), types...)
	h.holdHub[tree] = append([]uint64(nil), hubIDs...)
	return nil
}

func (h *hubs) ReleaseTree(_ context.Context, tree string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.held, tree)
	delete(h.holdHub, tree)
	return nil
}

// ---- the tree rig

type treeRig struct {
	*rig
	rec    *recipes
	groups *groups
	hubs   *hubs
	trees  *application.Trees
}

func owned(me uint8) *domain.OwnedBlueprint { return &domain.OwnedBlueprint{ME: me} }

// chain is: hull (1 per run) = 3 mineral + 2 shared + 1 component + 1 rareBit;
// component (1 per run) = 5 mineral + 4 shared. Both blueprints are owned; rareBit has no recipe.
func chain() map[id.Type][]domain.Recipe {
	return map[id.Type][]domain.Recipe{
		hull: {{Blueprint: 9_000, ProductPerRun: 1, TimeSeconds: 600, Owned: owned(10), Materials: []domain.Material{
			{TypeID: mineral, Base: 3}, {TypeID: shared, Base: 2}, {TypeID: component, Base: 1}, {TypeID: rareBit, Base: 1}}}},
		component: {{Blueprint: 9_001, ProductPerRun: 1, TimeSeconds: 300, Owned: owned(10), Materials: []domain.Material{
			{TypeID: mineral, Base: 5}, {TypeID: shared, Base: 4}, {TypeID: extra, Base: 1}}}},
	}
}

func setupTrees(t *testing.T) *treeRig {
	t.Helper()
	r := setup(t)
	tr := &treeRig{rig: r, rec: &recipes{by: chain()}, groups: &groups{free: map[id.Type][]application.FreeGroup{}},
		hubs: &hubs{quotes: map[[2]uint64]market.DepthQuote{}, held: map[string][]id.Type{}, holdHub: map[string][]uint64{}}}
	tr.trees = tr.newTrees(nil)
	return tr
}

func (tr *treeRig) newTrees(mod func(*application.TreeDeps)) *application.Trees {
	tr.t.Helper()
	tr.seq++
	d := application.TreeDeps{Service: tr.svc, Store: tr.store, Recipes: tr.rec, Materials: need{}, Stock: tr.groups, Hubs: tr.hubs,
		Plans: tr.plans, Clock: tr.clk, IDs: &descending{n: 1 << 40}}
	if mod != nil {
		mod(&d)
	}
	trees, err := application.NewTrees(d)
	if err != nil {
		tr.t.Fatal(err)
	}
	return trees
}

func spec(build bool) application.TreeSpec {
	return application.TreeSpec{Root: hull, Units: 2, Source: source(), LocationID: home, BuildAll: build}
}

func nodeOf(t *testing.T, v application.TreeView, typ id.Type) application.NodeView {
	t.Helper()
	for _, n := range v.Nodes {
		if n.Type == typ {
			return n
		}
	}
	t.Fatalf("no node of type %d in %+v", typ, v.Nodes)
	return application.NodeView{}
}

func planningRows(r *rig) int {
	n := 0
	for _, tb := range []string{"planning_goals", "planning_lines", "planning_suggestions", "planning_receipts", "planning_trees",
		"planning_tree_goals", "planning_tree_picks", "planning_tree_settings"} {
		n += r.count(`SELECT count(*) FROM ` + tb)
	}
	return n
}

// descending hands out ids that sort backwards, so an order that leans on the id instead of the
// tree's own creation order shows up as a failure.
type descending struct {
	mu sync.Mutex
	n  uint64
}

func (d *descending) Hex() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n--
	return fmt.Sprintf("%032x", d.n)
}

var errDown = errors.New("neighbour down")

func isErr(err, want error) bool { return errors.Is(err, want) }

func isInvalid(err error) bool {
	var i application.Invalid
	return errors.As(err, &i)
}

type (
	domainRecipe   = domain.Recipe
	domainMaterial = domain.Material
)

var domainErrTreeCycle = domain.ErrTreeCycle
