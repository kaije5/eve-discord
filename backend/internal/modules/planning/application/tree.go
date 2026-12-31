package application

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// TreeStore persists build trees. Every method is scoped to a workspace: another workspace's tree
// answers ErrNotFound. Errors that are not the module's own become ErrUnavailable.
type TreeStore interface {
	// Trees reads every tree of the workspace with its goals and picks, in creation order.
	Trees(ctx context.Context, ws id.Workspace) ([]TreeRow, error)
	// TreeSummaries reads the headers of the workspace's newest trees, newest first, at most limit.
	TreeSummaries(ctx context.Context, ws id.Workspace, limit int) ([]TreeSummary, error)
	// ApplyTree applies one tree change atomically under the workspace lock.
	ApplyTree(ctx context.Context, ws id.Workspace, w TreeWrite, now clock.Millis) error
	// WritePick sets the pilot's pick for a node, or clears it when p is nil, under the tree's
	// version. It is a change of the tree: the version rises.
	WritePick(ctx context.Context, ws id.Workspace, tree string, version uint64, node id.Type, p *PickRow, now clock.Millis) error
	// DropPicks removes picks whose evidence changed. It is the refresh's own write: it keeps the
	// tree version and repeating it changes nothing.
	DropPicks(ctx context.Context, ws id.Workspace, tree string, nodes []id.Type) error
	// Settings reads the workspace's hub settings; ok is false when none were saved.
	Settings(ctx context.Context, ws id.Workspace) (s HubSettings, ok bool, err error)
	// PutSettings replaces the workspace's hub settings.
	PutSettings(ctx context.Context, ws id.Workspace, s HubSettings, now clock.Millis) error
	// PutDefaultSettings saves the settings only when none exist and says whether it did.
	PutDefaultSettings(ctx context.Context, ws id.Workspace, s HubSettings, now clock.Millis) (bool, error)
	// ActiveTrees lists every active tree of every workspace, for the repair at start.
	ActiveTrees(ctx context.Context) ([]TreeRef, error)
}

// TreeRef names an active tree and its workspace.
type TreeRef struct {
	Workspace id.Workspace
	Tree      string
}

// MaxHubs is the most hubs one workspace compares prices at.
const MaxHubs = 8

// HubSettings are the market settings of a workspace's build planner: the hubs prices are compared
// at, the hub owned inputs are valued at, and an optional hauling rate in hundredths of ISK per
// cubic metre. With no rate hauling is not counted. A workspace that saved none has no hubs.
type HubSettings struct {
	Hubs         []uint64
	ValuationHub uint64
	HaulingRate  *int64
	// FacilityProfile is the name of the facility profile the tree builds in; empty means none was
	// chosen and the install cost uses the workspace's only profile, if it has just one.
	FacilityProfile string
}

// TreeDeps are what the tree use cases need. NewTrees refuses a missing required one.
type TreeDeps struct {
	// Service is the goal service the tree's goals live in; its refresh gives the line positions.
	Service   *Service
	Store     TreeStore
	Recipes   Recipes
	Materials Materials
	Stock     StockGroups
	Hubs      HubPrices
	Plans     Plans
	// Installs and Volumes may be nil: install costs are then unknown and hauling is not counted.
	Installs Installs
	Volumes  Volumes
	// Profiles lists the workspace's facility profile names, to check the chosen one. May be nil:
	// no profile can then be chosen.
	Profiles FacilityProfiles
	// Catalog may be nil: a workspace that saved no hubs then has none, as before.
	Catalog HubCatalog
	// TripLines may be nil: then accepting a buy answers ErrUnavailable.
	TripLines TripLines
	Clock     clock.Clock
	IDs       id.Generator
}

// Trees are the use cases of the build planner.
type Trees struct{ d TreeDeps }

// NewTrees builds the tree use cases.
func NewTrees(d TreeDeps) (*Trees, error) {
	switch {
	case d.Service == nil, d.Store == nil, d.Recipes == nil, d.Materials == nil, d.Stock == nil, d.Hubs == nil,
		d.Plans == nil, d.Clock == nil, d.IDs == nil:
		return nil, errors.New("planning: a required tree dependency is missing")
	}
	return &Trees{d: d}, nil
}

// TreeSpec is a tree to preview or create: the product, how many, and where it is built.
type TreeSpec struct {
	Root  id.Type
	Units uint64
	// Source and LocationID are the stock group of the build location.
	Source     inventory.Source
	LocationID uint64
	// BuildAll builds every part that has an owned recipe ("build with prerequisites").
	BuildAll bool
	// Build lists further parts to build.
	Build []id.Type
}

// NodeView is one part of a tree.
type NodeView struct {
	Type      id.Type
	Depth     int
	Quantity  uint64
	Mode      domain.Mode
	Buildable bool
	Reason    domain.Reason
	Runs      uint64
	Surplus   uint64
	Inputs    []domain.Input
	// GoalID is the goal that builds the part; empty for a part that is bought.
	GoalID string
	// Position is how the parent lines that need the part stand, added up. Nil for the root and for
	// a preview, which have no goals.
	Position *NodePosition
	Stock    StockView
	// CommittedNotOnTrip: the pilot committed to buy this part but no trip line carries the
	// purchase. Accepting the buy again completes it.
	CommittedNotOnTrip bool
	// Build is the cost of building the part (unknown for a part that is bought or cannot be
	// built), Offers the cost of buying it at each hub, Verdict which is cheaper when that can be
	// said. Seconds is the job time of a built part, shown beside the cost.
	Build   domain.Figure
	Offers  []domain.HubOffer
	Verdict domain.Verdict
	Seconds *uint64
}

// NodePosition is the sum of the positions of every line that needs the part. The four amounts add
// up to the part's quantity.
type NodePosition struct {
	Received        uint64
	NeededNow       uint64
	ExpectedLocally uint64
	StillToBuy      uint64
	ToBuild         uint64
}

// PickView is the stock of one group a part would be taken from.
type PickView struct {
	Key inventory.GroupKey
	// Free is the group's free units, net of every reservation.
	Free uint64
	// Units is how many of the part this group supplies.
	Units uint64
	// Counts is true only for the build location's group: its units are needed now. Stock held
	// elsewhere is advice; moving it is the pilot's job (decision D3).
	Counts bool
	// Override is true when the pilot chose this group.
	Override bool
}

// StockView is where the part's stock would come from. Picks is empty when no group has free units.
type StockView struct {
	Picks []PickView
}

// TreeView is a tree as shown. A preview has no ID and no version.
type TreeView struct {
	ID         string
	Version    uint64
	Root       id.Type
	Units      uint64
	Source     inventory.Source
	LocationID uint64
	Nodes      []NodeView
}

// neighbourOr maps a port failure like neighbour does; a TreeError and a validation stay as they are.
func treeFailure(err error) error {
	var te *domain.TreeError
	switch {
	case err == nil, fault.IsCancellation(err), errors.As(err, &te):
		return err
	}
	slog.Warn("planning could not read another module", "error", err)
	return Unavailable(err)
}

// expand fetches the recipes the walk can reach and expands the tree. The fetch goes level by
// level through the materials of every owned recipe; a tree whose reach passes the node bound is
// refused as the expansion itself would refuse it.
func (t *Trees) expand(ctx context.Context, ws id.Workspace, spec TreeSpec) (domain.Tree, error) {
	if spec.Units == 0 || spec.Units > domain.MaxQuantity {
		return domain.Tree{}, Invalid("Units must be from 1 to 2147483647.")
	}
	recipes := map[id.Type][]domain.Recipe{}
	seen := map[id.Type]bool{spec.Root: true}
	frontier := []id.Type{spec.Root}
	for len(frontier) > 0 {
		got, err := t.d.Recipes.RecipesFor(ctx, ws, frontier)
		if err != nil {
			return domain.Tree{}, treeFailure(err)
		}
		var next []id.Type
		for _, typ := range frontier {
			rs := got[typ]
			recipes[typ] = rs
			for _, r := range rs {
				if r.Owned == nil {
					continue
				}
				for _, m := range r.Materials {
					if !seen[m.TypeID] {
						if len(seen) >= 4*domain.MaxNodes {
							return domain.Tree{}, &domain.TreeError{Kind: domain.ErrTreeLimit, Limit: domain.LimitNodes, Type: m.TypeID}
						}
						seen[m.TypeID] = true
						next = append(next, m.TypeID)
					}
				}
			}
		}
		frontier = next
	}
	build := make(map[id.Type]bool, len(spec.Build))
	for _, b := range spec.Build {
		build[b] = true
	}
	tree, err := domain.Expand(domain.ExpandInput{Root: spec.Root, Units: spec.Units, Recipes: recipes,
		Need: t.d.Materials.Need, BuildAll: spec.BuildAll, Build: build})
	if err != nil {
		return domain.Tree{}, treeFailure(err)
	}
	return tree, nil
}

// autoPicks is the deterministic pick order of L03 design 4.3: the group at the build location
// first, then the other groups by free units, most first, then the lowest location, until the
// quantity is covered. Only the build location's group counts as needed now.
func autoPicks(quantity uint64, source inventory.Source, location uint64, groups []FreeGroup) []PickView {
	ordered := append([]FreeGroup(nil), groups...)
	here := func(g FreeGroup) bool { return g.Key.Source == source && g.Key.LocationID == location }
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		switch {
		case here(a) != here(b):
			return here(a)
		case a.Free != b.Free:
			return a.Free > b.Free
		}
		return a.Key.Compare(b.Key) < 0
	})
	var out []PickView
	left := quantity
	for _, g := range ordered {
		if left == 0 {
			break
		}
		if g.Free == 0 {
			continue
		}
		take := g.Free
		if take > left {
			take = left
		}
		out = append(out, PickView{Key: g.Key, Free: g.Free, Units: take, Counts: here(g)})
		left -= take
	}
	return out
}

// nodeViews turns an expanded tree into node views: the goal of each built node, the position of
// the lines that need it, and the stock it would be taken from. views holds the tree's goals.
//
// A stored pick shows in place of the automatic one while its group still has at least the free units
// it had when the pilot chose it. When the group has fewer, or is gone, the pick is dropped: the
// node is returned in dropped and shows the automatic pick again.
func (t *Trees) nodeViews(ctx context.Context, a actor.Actor, tree domain.Tree, spec TreeSpec, goals map[id.Type]string, views map[string]GoalView, onTrip map[string]bool, picks []PickRow) (out []NodeView, dropped []id.Type, err error) {
	var types []id.Type
	for _, n := range tree.Nodes {
		if n.Type != tree.Root {
			types = append(types, n.Type)
		}
	}
	free, err := t.d.Stock.FreeByType(ctx, a, types)
	if err != nil {
		return nil, nil, treeFailure(err)
	}
	override := map[id.Type]*PickView{}
	for _, p := range picks {
		var live *FreeGroup
		for i := range free[p.Node] {
			if free[p.Node][i].Key == p.Key {
				live = &free[p.Node][i]
			}
		}
		if live == nil || live.Free < p.FreeUnits {
			dropped = append(dropped, p.Node)
			continue
		}
		override[p.Node] = &PickView{Key: p.Key, Free: live.Free, Override: true}
	}
	out = make([]NodeView, 0, len(tree.Nodes))
	for _, n := range tree.Nodes {
		nv := NodeView{Type: n.Type, Depth: n.Depth, Quantity: n.Quantity, Mode: n.Mode, Buildable: n.Buildable,
			Reason: n.Reason, Runs: n.Runs, Surplus: n.Surplus, Inputs: n.Inputs, GoalID: goals[n.Type]}
		if n.Type != tree.Root {
			nv.Stock.Picks = autoPicks(n.Quantity, spec.Source, spec.LocationID, free[n.Type])
			if o := override[n.Type]; o != nil {
				o.Units = n.Quantity
				if o.Free < o.Units {
					o.Units = o.Free
				}
				o.Counts = o.Key.Source == spec.Source && o.Key.LocationID == spec.LocationID
				nv.Stock.Picks = []PickView{*o}
			}
			if views != nil {
				pos := &NodePosition{}
				for _, g := range goals {
					for _, sg := range views[g].Suggestions {
						if sg.TypeID == n.Type && sg.Kind == Shopping && sg.Status == Committed && !onTrip[sg.RequirementRef] && currentRevision(views[g], sg) {
							nv.CommittedNotOnTrip = true
						}
					}
					for _, l := range views[g].Lines {
						if l.TypeID == n.Type {
							pos.Received, pos.NeededNow = sat(pos.Received, l.Received), sat(pos.NeededNow, l.NeededNow)
							pos.ExpectedLocally, pos.StillToBuy = sat(pos.ExpectedLocally, l.ExpectedLocally), sat(pos.StillToBuy, l.StillToBuy)
							pos.ToBuild = sat(pos.ToBuild, l.ToBuild)
						}
					}
				}
				nv.Position = pos
			}
		}
		out = append(out, nv)
	}
	if err := t.price(ctx, a, tree, spec, free, out); err != nil {
		return nil, nil, err
	}
	return out, dropped, nil
}

// Preview expands a tree and shows it. It writes nothing and registers no market demand.
func (t *Trees) Preview(ctx context.Context, a actor.Actor, spec TreeSpec) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	tree, err := t.expand(ctx, ws, spec)
	if err != nil {
		return TreeView{}, err
	}
	nodes, _, err := t.nodeViews(ctx, a, tree, spec, nil, nil, nil, nil)
	if err != nil {
		return TreeView{}, err
	}
	return TreeView{Root: spec.Root, Units: spec.Units, Source: spec.Source, LocationID: spec.LocationID, Nodes: nodes}, nil
}

// planned is the goals a tree needs for a set of built nodes.
type planned struct {
	// order is the built nodes leaves-first.
	order []domain.Node
	// goal maps a built node to its goal id.
	goal map[id.Type]string
}

func goalName(t id.Type) string { return "Build " + strconv.FormatUint(uint64(t), 10) }

// lines are the inputs of a built node: a part built by its own goal is a build line, any other a
// buy line, unless keep says the pilot already set another policy on the line.
func (p planned) lines(n domain.Node, keep map[id.Type]domain.Policy) []LineSpec {
	out := make([]LineSpec, 0, len(n.Inputs))
	for _, in := range n.Inputs {
		spec := LineSpec{TypeID: in.Type, Quantity: in.Need, Policy: domain.Buy}
		if g, ok := p.goal[in.Type]; ok {
			spec.Policy, spec.BuildGoal = domain.Build, g
		} else if k, ok := keep[in.Type]; ok && k != domain.Build {
			spec.Policy = k
		}
		out = append(out, spec)
	}
	return out
}

// Create expands the tree and writes it: one goal per built node, leaves first, and one tree row.
// Nothing is written when the tree is over a limit or has nothing to build. The tree's markets are
// held afterwards; a failure there is logged and leaves the tree created, and the repair at start
// (RestoreHolds) or the next change holds them again.
func (t *Trees) Create(ctx context.Context, a actor.Actor, spec TreeSpec) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	tree, err := t.expand(ctx, ws, spec)
	if err != nil {
		return TreeView{}, err
	}
	built := tree.BuildOrder()
	if len(built) == 0 {
		return TreeView{}, Invalid("There is no blueprint of yours that makes this product, so there is nothing to build.")
	}
	byType := map[id.Type]domain.Node{}
	for _, n := range tree.Nodes {
		byType[n.Type] = n
	}
	p := planned{goal: map[id.Type]string{}}
	for _, typ := range built {
		p.order = append(p.order, byType[typ])
		p.goal[typ] = t.d.IDs.Hex()
	}
	treeID := t.d.IDs.Hex()
	w := TreeWrite{Create: &NewTreeRow{ID: treeID, Root: spec.Root, Units: spec.Units, Source: spec.Source, LocationID: spec.LocationID}}
	for _, n := range p.order {
		w.Inserts = append(w.Inserts, TreeGoalInsert{Node: n.Type, Depth: n.Depth, Goal: NewGoalRow{ID: p.goal[n.Type], Name: goalName(n.Type),
			Product: n.Type, Units: n.Quantity, Source: spec.Source, LocationID: spec.LocationID, Lines: p.lines(n, nil)}})
	}
	if err := t.d.Store.ApplyTree(ctx, ws, w, t.d.Clock.Now()); err != nil {
		return TreeView{}, err
	}
	t.hold(ctx, ws, treeID)
	return t.Get(ctx, a, treeID)
}

func findTree(rows []TreeRow, tree string) *TreeRow {
	for i := range rows {
		if rows[i].ID == tree {
			return &rows[i]
		}
	}
	return nil
}

// List shows the headers of the workspace's trees, newest first, at most MaxListedTrees. It reads
// the store only: no price, stock or goal is read, so it is cheap and cannot fail on a neighbour.
func (t *Trees) List(ctx context.Context, a actor.Actor) ([]TreeSummary, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return nil, err
	}
	return t.d.Store.TreeSummaries(ctx, ws, MaxListedTrees)
}

// Get refreshes the tree's goals and shows the tree.
func (t *Trees) Get(ctx context.Context, a actor.Actor, tree string) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	rows, err := t.d.Store.Trees(ctx, ws)
	if err != nil {
		return TreeView{}, err
	}
	row := findTree(rows, tree)
	if row == nil {
		return TreeView{}, ErrNotFound
	}
	spec := specOf(*row)
	goals := map[id.Type]string{}
	for _, g := range row.Goals {
		goals[g.Node] = g.GoalID
	}
	expanded, err := t.expand(ctx, ws, spec)
	if err != nil {
		return TreeView{}, err
	}
	all, err := t.d.Service.sync(ctx, a)
	if err != nil {
		return TreeView{}, err
	}
	views := make(map[string]GoalView, len(all))
	for _, g := range all {
		views[g.ID] = g
	}
	lines, err := t.d.Service.d.Trips.Delivered(ctx, a, RefPrefix)
	if err != nil {
		return TreeView{}, treeFailure(err)
	}
	onTrip := make(map[string]bool, len(lines))
	for _, l := range lines {
		onTrip[l.RequirementRef] = true
	}
	nodes, dropped, err := t.nodeViews(ctx, a, expanded, spec, goals, views, onTrip, row.Picks)
	if err != nil {
		return TreeView{}, err
	}
	if len(dropped) > 0 {
		if err := t.d.Store.DropPicks(ctx, ws, row.ID, dropped); err != nil {
			return TreeView{}, err
		}
	}
	return TreeView{ID: row.ID, Version: row.Version, Root: row.Root, Units: row.Units, Source: row.Source, LocationID: row.LocationID, Nodes: nodes}, nil
}

// activeTree finds the pilot's tree and checks the version the caller saw. A cancelled tree or a
// moved version is a conflict.
func (t *Trees) activeTree(ctx context.Context, ws id.Workspace, tree string, version uint64) (*TreeRow, error) {
	rows, err := t.d.Store.Trees(ctx, ws)
	if err != nil {
		return nil, err
	}
	row := findTree(rows, tree)
	if row == nil {
		return nil, ErrNotFound
	}
	if row.State != TreeActive || row.Version != version {
		return nil, ErrConflict
	}
	return row, nil
}

// SetPick records the pilot's choice of the stock group that supplies a part. The group must hold
// free units of that part now; the units it holds are stored with the pick, and a later refresh
// drops the pick when the group falls below them. Stock away from the build location stays advice.
func (t *Trees) SetPick(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type, key inventory.GroupKey) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	row, err := t.activeTree(ctx, ws, tree, version)
	if err != nil {
		return TreeView{}, err
	}
	if node == row.Root || key.TypeID != node {
		return TreeView{}, Invalid("Pick a stock group of one of the tree's parts.")
	}
	groups, err := t.d.Stock.FreeByType(ctx, a, []id.Type{node})
	if err != nil {
		return TreeView{}, treeFailure(err)
	}
	var free uint64
	for _, g := range groups[node] {
		if g.Key == key {
			free = g.Free
		}
	}
	if free == 0 {
		return TreeView{}, Invalid("That stock group has no free units of this part.")
	}
	if err := t.d.Store.WritePick(ctx, ws, tree, version, node, &PickRow{Node: node, Key: key, FreeUnits: free}, t.d.Clock.Now()); err != nil {
		return TreeView{}, err
	}
	return t.Get(ctx, a, tree)
}

// ClearPick removes the pilot's pick of a part; the automatic pick shows again.
func (t *Trees) ClearPick(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	if _, err := t.activeTree(ctx, ws, tree, version); err != nil {
		return TreeView{}, err
	}
	if err := t.d.Store.WritePick(ctx, ws, tree, version, node, nil, t.d.Clock.Now()); err != nil {
		return TreeView{}, err
	}
	return t.Get(ctx, a, tree)
}

// sameLines is true when a goal already has exactly these inputs.
func sameLines(have []LineRow, want []LineSpec) bool {
	n := 0
	for _, l := range have {
		if !l.Active {
			continue
		}
		n++
		found := false
		for _, w := range want {
			if w.TypeID == l.TypeID && w.Quantity == l.Quantity && w.Policy == l.Policy && w.BuildGoal == l.BuildGoal {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return n == len(want)
}

// reconcile works out what the goals of a tree must become for the tree as expanded now: goals for
// nodes that are newly built (leaves first), edits of the goals whose units or inputs changed, and
// cancels of the goals of parts that are no longer built. A line that was already waiting keeps its
// policy; an unchanged goal is not touched, so its revisions and version stay.
func (t *Trees) reconcile(ctx context.Context, ws id.Workspace, row *TreeRow, expanded domain.Tree, snap Snapshot) (TreeWrite, error) {
	goalRows := map[string]GoalRow{}
	for _, g := range snap.Goals {
		goalRows[g.ID] = g
	}
	existing := map[id.Type]string{}
	for _, g := range row.Goals {
		existing[g.Node] = g.GoalID
	}
	byType := map[id.Type]domain.Node{}
	for _, n := range expanded.Nodes {
		byType[n.Type] = n
	}
	p := planned{goal: map[id.Type]string{}}
	for _, typ := range expanded.BuildOrder() {
		p.order = append(p.order, byType[typ])
		if g, ok := existing[typ]; ok {
			p.goal[typ] = g
		} else {
			p.goal[typ] = t.d.IDs.Hex()
		}
	}
	w := TreeWrite{Tree: row.ID, Version: row.Version}
	for _, n := range p.order {
		gid := p.goal[n.Type]
		if _, ok := existing[n.Type]; !ok {
			w.Inserts = append(w.Inserts, TreeGoalInsert{Node: n.Type, Depth: n.Depth, Goal: NewGoalRow{ID: gid, Name: goalName(n.Type),
				Product: n.Type, Units: n.Quantity, Source: row.Source, LocationID: row.LocationID, Lines: p.lines(n, nil)}})
			continue
		}
		have, ok := goalRows[gid]
		if !ok || have.State != GoalActive {
			return TreeWrite{}, ErrConflict
		}
		keep := map[id.Type]domain.Policy{}
		for _, l := range have.Lines {
			if l.Active {
				keep[l.TypeID] = l.Policy
			}
		}
		lines := p.lines(n, keep)
		if have.Units != n.Quantity || !sameLines(have.Lines, lines) {
			w.Edits = append(w.Edits, GoalEditWrite{Goal: gid, Version: have.Version, Name: have.Name, Units: n.Quantity, Lines: lines})
		}
	}
	var plans []industry.PlanView
	loadedPlans := false
	for _, g := range row.Goals {
		if _, still := p.goal[g.Node]; still {
			continue
		}
		have, ok := goalRows[g.GoalID]
		if !ok || have.State == GoalCancelled {
			return TreeWrite{}, ErrConflict
		}
		if have.State == GoalCompleted {
			return TreeWrite{}, ErrPlanStarted
		}
		if have.PlanID != nil {
			if !loadedPlans {
				ov, err := t.d.Plans.Overview(ctx, ws)
				if err != nil {
					return TreeWrite{}, treeFailure(err)
				}
				plans, loadedPlans = ov.Plans, true
			}
			for _, pl := range plans {
				if pl.ID == *have.PlanID && (pl.Status == industry.Running || pl.Status == industry.Finished || pl.Status == industry.Delivered) {
					return TreeWrite{}, ErrPlanStarted
				}
			}
		}
		w.Cancels = append(w.Cancels, GoalCancelWrite{Goal: g.GoalID, Version: have.Version})
	}
	return w, nil
}

// Flip sets a part to build or to buy and brings the tree's goals in step. Flipping to build
// needs an owned blueprint; the root is always built. Flipping to buy cancels the part's goal and
// those of parts only it needed, and is refused while their plan is running or finished. Committed
// suggestions and trip lines are never touched: a parent line's new revision makes an old commitment
// outdated, which the goal reports. A refused flip writes nothing.
func (t *Trees) Flip(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type, mode domain.Mode) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	row, err := t.activeTree(ctx, ws, tree, version)
	if err != nil {
		return TreeView{}, err
	}
	if mode != domain.ModeBuild && mode != domain.ModeBuy {
		return TreeView{}, Invalid("A part is built or bought.")
	}
	if node == row.Root && mode == domain.ModeBuy {
		return TreeView{}, Invalid("The product of the tree is always built. Cancel the tree to stop building it.")
	}
	spec := TreeSpec{Root: row.Root, Units: row.Units, Source: row.Source, LocationID: row.LocationID}
	build := map[id.Type]bool{}
	for _, g := range row.Goals {
		build[g.Node] = true
	}
	current, err := t.expand(ctx, ws, TreeSpec{Root: spec.Root, Units: spec.Units, Build: keys(build)})
	if err != nil {
		return TreeView{}, err
	}
	var found *domain.Node
	for i := range current.Nodes {
		if current.Nodes[i].Type == node {
			found = &current.Nodes[i]
		}
	}
	if found == nil {
		return TreeView{}, Invalid("That part is not in this tree.")
	}
	if mode == domain.ModeBuild {
		if !found.Buildable {
			return TreeView{}, Invalid("There is no blueprint of yours that makes that part, so it can only be bought.")
		}
		build[node] = true
	} else {
		delete(build, node)
	}
	spec.Build = keys(build)
	expanded, err := t.expand(ctx, ws, spec)
	if err != nil {
		return TreeView{}, err
	}
	snap, err := t.d.Service.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return TreeView{}, err
	}
	w, err := t.reconcile(ctx, ws, row, expanded, snap)
	if err != nil {
		return TreeView{}, err
	}
	if err := t.d.Store.ApplyTree(ctx, ws, w, t.d.Clock.Now()); err != nil {
		return TreeView{}, err
	}
	t.hold(ctx, ws, tree)
	return t.Get(ctx, a, tree)
}

func keys(m map[id.Type]bool) []id.Type {
	out := make([]id.Type, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func specOf(row TreeRow) TreeSpec {
	spec := TreeSpec{Root: row.Root, Units: row.Units, Source: row.Source, LocationID: row.LocationID}
	for _, g := range row.Goals {
		spec.Build = append(spec.Build, g.Node)
	}
	return spec
}

// holdTypes is every type of the tree as it stands: the markets its prices are read from.
func (t *Trees) holdTypes(ctx context.Context, ws id.Workspace, row TreeRow) ([]id.Type, error) {
	tree, err := t.expand(ctx, ws, specOf(row))
	if err != nil {
		return nil, err
	}
	types := make([]id.Type, 0, len(tree.Nodes))
	for _, n := range tree.Nodes {
		types = append(types, n.Type)
	}
	return types, nil
}

func (t *Trees) holdRow(ctx context.Context, ws id.Workspace, row TreeRow) error {
	if row.State != TreeActive {
		return t.d.Hubs.ReleaseTree(ctx, row.ID)
	}
	set, err := t.settings(ctx, ws)
	if err != nil {
		return err
	}
	types, err := t.holdTypes(ctx, ws, row)
	if err != nil {
		return err
	}
	return t.d.Hubs.HoldTree(ctx, row.ID, set.Hubs, types)
}

// hold makes the market holds of a tree match the tree as stored. It runs after the change that
// needs it; that change has already happened, so a failure is logged, not returned.
func (t *Trees) hold(ctx context.Context, ws id.Workspace, tree string) {
	rows, err := t.d.Store.Trees(ctx, ws)
	if err == nil {
		if row := findTree(rows, tree); row != nil {
			err = t.holdRow(ctx, ws, *row)
		}
	}
	if err != nil && !fault.IsCancellation(err) {
		slog.Warn("planning could not register the market demand of a tree", "error", err)
	}
}

// RestoreHolds is the repair at start: it holds again the markets of every active tree, which
// a registration lost between a tree's commit and its hold needs (market data's Reconcile rebuilds
// schedules from stored holders; it does not recount them). It is idempotent. It carries on past a
// tree it cannot restore and returns how many it did restore with the failures joined.
func (t *Trees) RestoreHolds(ctx context.Context) (int, error) {
	refs, err := t.d.Store.ActiveTrees(ctx)
	if err != nil {
		return 0, err
	}
	var failed []error
	restored := 0
	byWorkspace := map[id.Workspace][]TreeRow{}
	for _, ref := range refs {
		rows, ok := byWorkspace[ref.Workspace]
		if !ok {
			if rows, err = t.d.Store.Trees(ctx, ref.Workspace); err != nil {
				failed = append(failed, err)
				continue
			}
			byWorkspace[ref.Workspace] = rows
		}
		row := findTree(rows, ref.Tree)
		if row == nil {
			continue
		}
		if err := t.holdRow(ctx, ref.Workspace, *row); err != nil {
			if fault.IsCancellation(err) {
				return restored, err
			}
			failed = append(failed, err)
			continue
		}
		restored++
	}
	return restored, errors.Join(failed...)
}

// Settings are the workspace's hub settings. A workspace that saved none gets the five trade hubs,
// found in the static data by fixed station id (see settings); with no catalog it has no hubs, never a guess.
func (t *Trees) Settings(ctx context.Context, a actor.Actor) (HubSettings, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return HubSettings{}, err
	}
	return t.settings(ctx, ws)
}

// SetSettings replaces the hub settings. The valuation hub is one of the hubs; at most eight hubs.
// The markets of every active tree of the workspace are held again for the new hubs.
func (t *Trees) SetSettings(ctx context.Context, a actor.Actor, s HubSettings) (HubSettings, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return HubSettings{}, err
	}
	seen := map[uint64]bool{}
	for _, h := range s.Hubs {
		if seen[h] {
			return HubSettings{}, Invalid("A hub is listed twice.")
		}
		seen[h] = true
	}
	switch {
	case len(s.Hubs) < 1 || len(s.Hubs) > MaxHubs:
		return HubSettings{}, Invalid("Choose 1 to 8 hubs.")
	case !seen[s.ValuationHub]:
		return HubSettings{}, Invalid("The hub that values owned stock must be one of the hubs.")
	case s.HaulingRate != nil && *s.HaulingRate < 0:
		return HubSettings{}, Invalid("The hauling rate cannot be negative.")
	}
	if err := t.checkProfile(ctx, a, s.FacilityProfile); err != nil {
		return HubSettings{}, err
	}
	if err := t.d.Store.PutSettings(ctx, ws, s, t.d.Clock.Now()); err != nil {
		return HubSettings{}, err
	}
	rows, err := t.d.Store.Trees(ctx, ws)
	if err != nil {
		return HubSettings{}, err
	}
	for _, row := range rows {
		if row.State == TreeActive {
			t.hold(ctx, ws, row.ID)
		}
	}
	return t.Settings(ctx, a)
}

// checkProfile accepts no profile, or the exact name of one of the workspace's own profiles. A name
// that cannot be checked (no read wired, or the read failed) is not accepted.
func (t *Trees) checkProfile(ctx context.Context, a actor.Actor, name string) error {
	if name == "" {
		return nil
	}
	if t.d.Profiles == nil {
		return Unavailable(errors.New("facility profiles are not wired"))
	}
	names, err := t.d.Profiles.Names(ctx, a)
	if err != nil {
		return treeFailure(err)
	}
	if slices.Contains(names, name) {
		return nil
	}
	return Invalid("That facility profile is not one of yours. Choose one from the list.")
}

// Cancel cancels the tree and every active goal of it, releases its market holds and leaves what
// the pilot committed (suggestions and trip lines) as it is. A running plan is not touched: a
// cancelled goal only stops tracking it.
func (t *Trees) Cancel(ctx context.Context, a actor.Actor, tree string, version uint64) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	row, err := t.activeTree(ctx, ws, tree, version)
	if err != nil {
		return TreeView{}, err
	}
	snap, err := t.d.Service.d.Store.Snapshot(ctx, ws)
	if err != nil {
		return TreeView{}, err
	}
	states := map[string]GoalRow{}
	for _, g := range snap.Goals {
		states[g.ID] = g
	}
	w := TreeWrite{Tree: tree, Version: version, CancelTree: true}
	for _, g := range row.Goals {
		if have, ok := states[g.GoalID]; ok && have.State == GoalActive {
			w.Cancels = append(w.Cancels, GoalCancelWrite{Goal: g.GoalID, Version: have.Version})
		}
	}
	if err := t.d.Store.ApplyTree(ctx, ws, w, t.d.Clock.Now()); err != nil {
		return TreeView{}, err
	}
	t.hold(ctx, ws, tree)
	return t.Get(ctx, a, tree)
}

// currentRevision is true when the suggestion belongs to the line's current revision.
func currentRevision(g GoalView, sg SuggestionView) bool {
	for _, l := range g.Lines {
		if l.LineNo == sg.LineNo {
			return l.Revision == sg.LineRevision
		}
	}
	return false
}

// tripFailure maps the kernel trips port's failures to the module's.
func tripFailure(err error) error {
	var refused trips.Refused
	switch {
	case err == nil, fault.IsCancellation(err):
		return err
	case errors.Is(err, trips.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, trips.ErrConflict):
		return ErrConflict
	case errors.Is(err, trips.ErrPaused):
		return err
	case errors.As(err, &refused):
		return Invalid(string(refused))
	}
	slog.Warn("planning could not write to a trip", "error", err)
	return Unavailable(err)
}

// OpenTrips are the trips that still take a return line, newest change first.
func (t *Trees) OpenTrips(ctx context.Context, a actor.Actor) ([]trips.OpenTrip, error) {
	if t.d.TripLines == nil {
		return nil, Unavailable(errors.New("trips are not wired"))
	}
	if _, err := workspaceOf(a); err != nil {
		return nil, err
	}
	out, err := t.d.TripLines.OpenTrips(ctx, a)
	return out, tripFailure(err)
}

// purchase is one parent line's open or committed shopping suggestion for a part.
type purchase struct {
	suggestion SuggestionView
}

// AcceptBuy is the pilot's confirmed purchase of a bought part: it commits the part's shopping
// suggestion of every goal that needs it, then puts one return line per suggestion on the trip,
// with the suggestion's reference, type and quantity. Nothing is typed by the pilot. It is safe to
// repeat: a commit is idempotent, and a line already on a trip (read through the delivered-lines
// view, which lists lines with nothing delivered yet) is not added again, even when the trip has
// since gone under way. A failure after the commit leaves a committed purchase with no trip line,
// which the view flags and repeating the accept completes. hold may be empty: the first hold that
// takes the item is used.
func (t *Trees) AcceptBuy(ctx context.Context, a actor.Actor, tree string, node id.Type, trip string, tripVersion uint64, hold string) (TreeView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TreeView{}, err
	}
	if t.d.TripLines == nil {
		return TreeView{}, Unavailable(errors.New("trips are not wired"))
	}
	if !t.d.Service.SuggestionsEnabled() {
		return TreeView{}, ErrSuggestionsOff
	}
	rows, err := t.d.Store.Trees(ctx, ws)
	if err != nil {
		return TreeView{}, err
	}
	row := findTree(rows, tree)
	if row == nil {
		return TreeView{}, ErrNotFound
	}
	if row.State != TreeActive {
		return TreeView{}, ErrConflict
	}
	expanded, err := t.expand(ctx, ws, specOf(*row))
	if err != nil {
		return TreeView{}, err
	}
	var found *domain.Node
	for i := range expanded.Nodes {
		if expanded.Nodes[i].Type == node {
			found = &expanded.Nodes[i]
		}
	}
	if found == nil || node == row.Root {
		return TreeView{}, Invalid("That part is not in this tree.")
	}
	if found.Mode != domain.ModeBuy {
		return TreeView{}, Invalid("That part is built, not bought.")
	}
	all, err := t.d.Service.sync(ctx, a)
	if err != nil {
		return TreeView{}, err
	}
	views := make(map[string]GoalView, len(all))
	for _, g := range all {
		views[g.ID] = g
	}
	var targets []purchase
	for _, tg := range row.Goals {
		g := views[tg.GoalID]
		for _, sg := range g.Suggestions {
			if sg.TypeID == node && sg.Kind == Shopping && sg.Quantity > 0 && (sg.Status == Open || sg.Status == Committed) && currentRevision(g, sg) {
				targets = append(targets, purchase{sg})
			}
		}
	}
	if len(targets) == 0 {
		return TreeView{}, Invalid("There is nothing left to buy of that part.")
	}
	for _, p := range targets {
		if p.suggestion.Status == Open {
			if _, err := t.d.Service.Commit(ctx, a, p.suggestion.ID); err != nil {
				return TreeView{}, err
			}
		}
	}
	lines, err := t.d.Service.d.Trips.Delivered(ctx, a, RefPrefix)
	if err != nil {
		return TreeView{}, treeFailure(err)
	}
	have := map[string]bool{}
	for _, l := range lines {
		have[l.RequirementRef+":"+strconv.FormatUint(uint64(l.TypeID), 10)] = true
	}
	version, first := tripVersion, true
	for _, p := range targets {
		sg := p.suggestion
		if have[sg.RequirementRef+":"+strconv.FormatUint(uint64(sg.TypeID), 10)] {
			continue
		}
		if !first {
			if version, err = t.tripVersion(ctx, a, trip); err != nil {
				return TreeView{}, err
			}
		}
		if err := t.addLine(ctx, a, trip, version, hold, sg); err != nil {
			return TreeView{}, err
		}
		first = false
	}
	return t.Get(ctx, a, tree)
}

func (t *Trees) tripVersion(ctx context.Context, a actor.Actor, trip string) (uint64, error) {
	open, err := t.d.TripLines.OpenTrips(ctx, a)
	if err != nil {
		return 0, tripFailure(err)
	}
	for _, o := range open {
		if o.ID == trip {
			return o.Version, nil
		}
	}
	return 0, ErrConflict
}

// addLine adds the return line to the chosen hold, or to the first hold of the trip that takes the
// item when none was chosen.
func (t *Trees) addLine(ctx context.Context, a actor.Actor, trip string, version uint64, hold string, sg SuggestionView) error {
	line := trips.NewReturnLine{TypeID: sg.TypeID, Quantity: sg.Quantity, RequirementRef: sg.RequirementRef}
	if hold != "" {
		line.HoldID = hold
		return tripFailure(t.d.TripLines.AddReturnLine(ctx, a, trip, version, line))
	}
	open, err := t.d.TripLines.OpenTrips(ctx, a)
	if err != nil {
		return tripFailure(err)
	}
	var candidates []trips.Hold
	onList := false
	for _, o := range open {
		if o.ID != trip {
			continue
		}
		onList = true
		for _, h := range o.Holds {
			if !h.Specialised || slices.Contains(h.Accepted, sg.TypeID) {
				candidates = append(candidates, h)
			}
		}
	}
	if !onList {
		return ErrNotFound
	}
	if len(candidates) == 0 {
		return Invalid("No hold of that trip takes this item.")
	}
	var last error
	for _, h := range candidates {
		line.HoldID = h.ID
		last = tripFailure(t.d.TripLines.AddReturnLine(ctx, a, trip, version, line))
		var invalid Invalid
		if last == nil || !errors.As(last, &invalid) {
			return last
		}
	}
	return last
}

// FacilityProfiles lists the names of the actor's workspace's facility profiles.
type FacilityProfiles interface {
	Names(ctx context.Context, a actor.Actor) ([]string, error)
}

// FacilityProfiles are the facility profile names a tree can build in.
func (t *Trees) FacilityProfiles(ctx context.Context, a actor.Actor) ([]string, error) {
	if _, err := workspaceOf(a); err != nil {
		return nil, err
	}
	if t.d.Profiles == nil {
		return nil, nil
	}
	names, err := t.d.Profiles.Names(ctx, a)
	return names, treeFailure(err)
}
