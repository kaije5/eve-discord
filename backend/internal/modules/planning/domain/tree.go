package domain

import (
	"errors"
	"fmt"
	"math/bits"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// The bounds of one build tree (L03 design 4.6, ADR 0046). They are constants, not settings. A tree
// over a bound is refused whole, naming the bound and the node that crossed it.
const (
	// MaxDepth is the deepest level below the root; the root is level 0.
	MaxDepth = 8
	// MaxNodes is the number of distinct item types in one tree.
	MaxNodes = 150
	// MaxBuildNodes is the number of nodes set to build, the root included. Each becomes a goal.
	MaxBuildNodes = 30
	// MaxInputs is the number of distinct materials of one node: the existing goal line limit.
	MaxInputs = 50
	// MaxQuantity is the largest quantity of one node: the existing inventory bound.
	MaxQuantity = 2_147_483_647
)

// Tree errors. Compare with errors.Is; errors.As to *TreeError names the limit and the node.
var (
	// ErrTreeCycle: a type needs itself through built parts. The whole expansion fails.
	ErrTreeCycle = errors.New("planning: the recipes of this tree loop back on themselves")
	// ErrTreeLimit: a bound of MaxDepth, MaxNodes, MaxBuildNodes or MaxInputs was crossed.
	ErrTreeLimit = errors.New("planning: the tree is over a limit")
	// ErrTooLarge: a quantity is above MaxQuantity or an exact product does not fit. Never wraps.
	ErrTooLarge = errors.New("planning: a quantity is too large")
	// ErrInvalidTree: the request or a recipe is malformed (zero units, zero per run, zero base).
	ErrInvalidTree = errors.New("planning: the tree request is not valid")
)

// Limit names the bound of an ErrTreeLimit.
type Limit string

const (
	LimitDepth      Limit = "depth"
	LimitNodes      Limit = "nodes"
	LimitBuildNodes Limit = "build_nodes"
	LimitInputs     Limit = "inputs"
)

// TreeError is a typed refusal that names the node it concerns.
type TreeError struct {
	Kind  error
	Limit Limit // set for ErrTreeLimit only
	Type  id.Type
}

func (e *TreeError) Error() string {
	if e.Limit != "" {
		return fmt.Sprintf("%v: %s, at type %d", e.Kind, e.Limit, e.Type)
	}
	return fmt.Sprintf("%v: at type %d", e.Kind, e.Type)
}

// Unwrap lets errors.Is match the kind.
func (e *TreeError) Unwrap() error { return e.Kind }

// Mode is what happens to a node: it is bought (or taken from stock) or built by a child goal.
type Mode string

const (
	ModeBuy   Mode = "buy"
	ModeBuild Mode = "build"
)

// Reason says why a figure or a choice is absent. The values are wire names.
type Reason string

const (
	// ReasonNoRecipe: the type has no manufacturing recipe in the imported static data (reactions
	// and invention are not imported), so it can only be bought or taken from stock.
	ReasonNoRecipe Reason = "no_recipe"
	// ReasonNoBlueprint: recipes exist but the pilot owns none of the blueprints (decision D2).
	ReasonNoBlueprint Reason = "no_blueprint"
)

// OwnedBlueprint is the pilot's own blueprint: its material and time efficiency.
type OwnedBlueprint struct{ ME, TE uint8 }

// Material is one input of a recipe for one run, before any efficiency.
type Material struct {
	TypeID id.Type
	Base   uint64
}

// Recipe is one manufacturing recipe as the application layer fetched it. Owned is nil when the
// pilot does not own the blueprint.
type Recipe struct {
	Blueprint     id.Type
	ProductPerRun uint64
	TimeSeconds   uint64
	Materials     []Material
	Owned         *OwnedBlueprint
}

// NeedFunc is the exact material rule of the industry module, handed in so the planner never keeps
// a second copy of it: the units of a material for a number of runs at a blueprint ME. It reports
// ErrTooLarge when the need does not fit in 64 bits.
type NeedFunc func(base, runs uint64, me uint8) (uint64, error)

// ExpandInput is everything Expand needs. Recipes holds the recipes of every type the walk can
// reach (the application layer fetches them); a type absent from the map has none.
type ExpandInput struct {
	Root    id.Type
	Units   uint64
	Recipes map[id.Type][]Recipe
	Need    NeedFunc
	// BuildAll builds every node that has an owned recipe ("build with prerequisites").
	BuildAll bool
	// Build lists further types to build. The root is built whenever it has an owned recipe.
	Build map[id.Type]bool
}

// Input is one material of a built node and the units it needs.
type Input struct {
	Type id.Type
	Need uint64
}

// Node is one item type of the tree. A part used by two parents is one node whose Quantity is the
// summed demand.
type Node struct {
	Type     id.Type
	Depth    int // longest path from the root; the root is 0
	Quantity uint64
	Mode     Mode
	// Reason is ReasonNoRecipe or ReasonNoBlueprint for a node that cannot be built, else empty.
	Reason Reason
	// Buildable: an owned recipe exists. A buildable node that is bought can be flipped to build.
	Buildable bool
	// Recipe is the chosen recipe: the owned one with the best ME (ties to the lowest blueprint
	// type id), else the lowest blueprint type id, shown for information. Nil when none exists.
	Recipe *Recipe
	// Runs, Surplus and Inputs are set for a built node. Surplus is the units made beyond the
	// quantity; it is reported and never credited to stock.
	Runs    uint64
	Surplus uint64
	Inputs  []Input
}

// Tree is an expanded build tree: nodes by depth, then by first discovery.
type Tree struct {
	Root  id.Type
	Nodes []Node
}

// BuildOrder lists the nodes set to build leaves-first, the order their goals are created in so a
// parent never claims stock a child needs.
func (t Tree) BuildOrder() []id.Type {
	var out []id.Type
	for i := len(t.Nodes) - 1; i >= 0; i-- {
		if t.Nodes[i].Mode == ModeBuild {
			out = append(out, t.Nodes[i].Type)
		}
	}
	return out
}

type visitState uint8

const (
	unvisited visitState = iota
	onPath
	done
)

type walkNode struct {
	typ      id.Type
	disc     int
	recipe   *Recipe
	built    bool
	state    visitState
	children []id.Type // distinct materials of a built node, in recipe order
	depth    int
	qty      uint64
}

type expander struct {
	in    ExpandInput
	nodes map[id.Type]*walkNode
	post  []id.Type // finish order; reversed it lists parents before children
	built int
}

// Expand walks the recipes from the root and returns the tree.
//
// Only built nodes are expanded: a node is built when it has an owned recipe and is the root, or
// BuildAll is set, or it is listed in Build. Every other node is a purchase leaf. Nodes are counted
// when a depth-first walk first reaches them, inputs in recipe order; a tree over a bound fails as
// a whole and names the node that crossed it. Quantities are summed over every parent before a node
// computes its runs, so a shared part is built or bought once.
func Expand(in ExpandInput) (Tree, error) {
	if in.Need == nil || in.Units == 0 {
		return Tree{}, &TreeError{Kind: ErrInvalidTree, Type: in.Root}
	}
	if in.Units > MaxQuantity {
		return Tree{}, &TreeError{Kind: ErrTooLarge, Type: in.Root}
	}
	e := &expander{in: in, nodes: map[id.Type]*walkNode{}}
	root, err := e.register(in.Root)
	if err != nil {
		return Tree{}, err
	}
	if err := e.visit(root); err != nil {
		return Tree{}, err
	}
	if err := e.levels(); err != nil {
		return Tree{}, err
	}
	if err := e.quantities(); err != nil {
		return Tree{}, err
	}
	return e.tree(), nil
}

func (e *expander) register(t id.Type) (*walkNode, error) {
	if len(e.nodes) >= MaxNodes {
		return nil, &TreeError{Kind: ErrTreeLimit, Limit: LimitNodes, Type: t}
	}
	n := &walkNode{typ: t, disc: len(e.nodes)}
	r, err := chooseRecipe(t, e.in.Recipes[t])
	if err != nil {
		return nil, err
	}
	n.recipe = r
	e.nodes[t] = n
	return n, nil
}

func chooseRecipe(t id.Type, rs []Recipe) (*Recipe, error) {
	var best *Recipe
	for i := range rs {
		r := &rs[i]
		if r.ProductPerRun == 0 {
			return nil, &TreeError{Kind: ErrInvalidTree, Type: t}
		}
		if best == nil || better(r, best) {
			best = r
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	cp.Materials = append([]Material(nil), best.Materials...)
	if best.Owned != nil {
		o := *best.Owned
		cp.Owned = &o
	}
	return &cp, nil
}

// better: an owned recipe beats an unowned one; among owned ones the higher ME wins; ties go to
// the lower blueprint type id.
func better(a, b *Recipe) bool {
	switch {
	case (a.Owned != nil) != (b.Owned != nil):
		return a.Owned != nil
	case a.Owned != nil && a.Owned.ME != b.Owned.ME:
		return a.Owned.ME > b.Owned.ME
	}
	return a.Blueprint < b.Blueprint
}

func (e *expander) wantsBuild(n *walkNode) bool {
	if n.recipe == nil || n.recipe.Owned == nil {
		return false
	}
	return n.typ == e.in.Root || e.in.BuildAll || e.in.Build[n.typ]
}

func (e *expander) visit(n *walkNode) error {
	if !e.wantsBuild(n) {
		n.state = done
		e.post = append(e.post, n.typ)
		return nil
	}
	e.built++
	if e.built > MaxBuildNodes {
		return &TreeError{Kind: ErrTreeLimit, Limit: LimitBuildNodes, Type: n.typ}
	}
	n.built = true
	seen := map[id.Type]bool{}
	for _, m := range n.recipe.Materials {
		if !seen[m.TypeID] {
			seen[m.TypeID] = true
			n.children = append(n.children, m.TypeID)
			if len(n.children) > MaxInputs {
				return &TreeError{Kind: ErrTreeLimit, Limit: LimitInputs, Type: m.TypeID}
			}
		}
	}
	n.state = onPath
	for _, c := range n.children {
		child := e.nodes[c]
		switch {
		case child == nil:
			var err error
			if child, err = e.register(c); err != nil {
				return err
			}
			if err := e.visit(child); err != nil {
				return err
			}
		case child.state == onPath:
			return &TreeError{Kind: ErrTreeCycle, Type: c}
		}
	}
	n.state = done
	e.post = append(e.post, n.typ)
	return nil
}

// levels sets each node's depth to its longest path from the root and enforces MaxDepth. The
// reversed finish order lists every parent before its children.
func (e *expander) levels() error {
	for i := len(e.post) - 1; i >= 0; i-- {
		n := e.nodes[e.post[i]]
		if n.depth > MaxDepth {
			return &TreeError{Kind: ErrTreeLimit, Limit: LimitDepth, Type: n.typ}
		}
		for _, c := range n.children {
			if child := e.nodes[c]; child.depth < n.depth+1 {
				child.depth = n.depth + 1
			}
		}
	}
	return nil
}

// quantities sums the demand over every parent, then derives runs, surplus and material needs.
func (e *expander) quantities() error {
	e.nodes[e.in.Root].qty = e.in.Units
	for i := len(e.post) - 1; i >= 0; i-- {
		n := e.nodes[e.post[i]]
		if !n.built {
			continue
		}
		r := n.recipe
		runs := n.qty / r.ProductPerRun
		if n.qty%r.ProductPerRun != 0 {
			runs++
		}
		for _, m := range r.Materials {
			if m.Base == 0 {
				return &TreeError{Kind: ErrInvalidTree, Type: m.TypeID}
			}
			need, err := e.in.Need(m.Base, runs, r.Owned.ME)
			switch {
			case errors.Is(err, ErrTooLarge):
				return &TreeError{Kind: ErrTooLarge, Type: m.TypeID}
			case err != nil:
				return fmt.Errorf("planning: material need of type %d for type %d: %w", m.TypeID, n.typ, err)
			case need == 0:
				return &TreeError{Kind: ErrInvalidTree, Type: m.TypeID}
			}
			child := e.nodes[m.TypeID]
			if need > MaxQuantity || child.qty+need > MaxQuantity {
				return &TreeError{Kind: ErrTooLarge, Type: m.TypeID}
			}
			child.qty += need
		}
	}
	return nil
}

func (e *expander) tree() Tree {
	list := make([]*walkNode, 0, len(e.nodes))
	for _, n := range e.nodes {
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].depth != list[j].depth {
			return list[i].depth < list[j].depth
		}
		return list[i].disc < list[j].disc
	})
	out := Tree{Root: e.in.Root, Nodes: make([]Node, 0, len(list))}
	for _, w := range list {
		n := Node{Type: w.typ, Depth: w.depth, Quantity: w.qty, Mode: ModeBuy, Recipe: w.recipe}
		switch {
		case w.recipe == nil:
			n.Reason = ReasonNoRecipe
		case w.recipe.Owned == nil:
			n.Reason = ReasonNoBlueprint
		default:
			n.Buildable = true
		}
		if w.built {
			n.Mode = ModeBuild
			r := w.recipe
			n.Runs = w.qty / r.ProductPerRun
			if w.qty%r.ProductPerRun != 0 {
				n.Runs++
			}
			n.Surplus = surplus(n.Runs, r.ProductPerRun, w.qty)
			n.Inputs = e.inputs(w, n.Runs)
		}
		out.Nodes = append(out.Nodes, n)
	}
	return out
}

// surplus is runs*perRun - quantity. runs*perRun is below quantity+perRun, so only an absurd
// per-run overflows; it then reports the largest value rather than wrapping.
func surplus(runs, perRun, qty uint64) uint64 {
	hi, lo := bits.Mul64(runs, perRun)
	if hi != 0 {
		return ^uint64(0)
	}
	return lo - qty
}

func (e *expander) inputs(w *walkNode, runs uint64) []Input {
	var out []Input
	at := map[id.Type]int{}
	for _, m := range w.recipe.Materials {
		need, _ := e.in.Need(m.Base, runs, w.recipe.Owned.ME) // already proved in quantities
		if i, ok := at[m.TypeID]; ok {
			out[i].Need += need
			continue
		}
		at[m.TypeID] = len(out)
		out = append(out, Input{Type: m.TypeID, Need: need})
	}
	return out
}
