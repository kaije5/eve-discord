package domain

import (
	"maps"
	"slices"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Resolution of a flat asset list into root places and categories (ADR 0030).
//
// ESI reports where each item is, not what it is inside of: a container or ship is another row,
// and the location of its contents points at it. Resolution walks that chain to the first place
// that is not an item. A chain that loops or runs too deep is unresolved: its quantity stays
// visible but is never eligible. A chain that leaves the snapshot is the same, except when its
// last item sits in a Hangar: ESI reports the items of a corporation structure as children of the
// structure's item id, which is not in the character's list, so that id is taken as the root place
// (the amendment "structures reported as items").

// MaxDepth is the most container hops followed from an item to its root place.
const MaxDepth = 24

// LocationKind is what a row's location id refers to.
type LocationKind uint8

const (
	LocationStation LocationKind = iota + 1
	LocationSolarSystem
	// LocationItem is another row of the snapshot: a container, ship or module.
	LocationItem
	// LocationOther is a structure or anything the character may not be able to name.
	LocationOther
)

// AssetRow is one asset as observed, without ESI types.
type AssetRow struct {
	ItemID       uint64
	TypeID       id.Type
	Quantity     uint64
	LocationID   uint64
	LocationKind LocationKind
	Flag         string
	Singleton    bool
}

// RootKind is what kind of place a resolved root is. Missing is an id that was not in the snapshot.
// The order is the order of stored groups.
type RootKind uint8

const (
	RootStation RootKind = iota + 1
	RootSolarSystem
	RootOther
	RootMissing
)

func (k RootKind) String() string {
	switch k {
	case RootStation:
		return "station"
	case RootSolarSystem:
		return "solar_system"
	case RootOther:
		return "other"
	case RootMissing:
		return "missing"
	}
	return "unknown"
}

// ParseRootKind reads a stored root kind.
func ParseRootKind(s string) (RootKind, bool) {
	for _, k := range []RootKind{RootStation, RootSolarSystem, RootOther, RootMissing} {
		if k.String() == s {
			return k, true
		}
	}
	return 0, false
}

// Reason is why a chain stayed unresolved.
type Reason uint8

const (
	ReasonNone Reason = iota
	ReasonMissingParent
	ReasonCycle
	ReasonTooDeep
	ReasonUnknownFlag
)

// Category is how a unit may be used. Only Eligible can be available stock.
type Category uint8

const (
	// Eligible is packaged or stackable stock in a hangar, or in an unlocked or locked container there.
	Eligible Category = iota + 1
	// Assembled is a singleton such as a ship or container in a hangar.
	Assembled
	// Fitted is fitted to a ship or module.
	Fitted
	// Hold is in a ship's cargo, drone bay or specialised hold.
	Hold
	// NonTransferable is in deliveries, asset safety, in space and the like.
	NonTransferable
	// Unresolved is any chain that cannot be followed; see Resolved.Reason.
	Unresolved
)

// String renders a category, with the reason for an unresolved one: "unresolved:cycle".
func (c Category) String() string {
	switch c {
	case Eligible:
		return "eligible"
	case Assembled:
		return "assembled"
	case Fitted:
		return "fitted"
	case Hold:
		return "hold"
	case NonTransferable:
		return "non_transferable"
	case Unresolved:
		return "unresolved"
	}
	return "unknown"
}

func (r Reason) String() string {
	switch r {
	case ReasonMissingParent:
		return "missing_parent"
	case ReasonCycle:
		return "cycle"
	case ReasonTooDeep:
		return "too_deep"
	case ReasonUnknownFlag:
		return "unknown_flag"
	}
	return ""
}

// Resolved is one asset with its root place and category.
type Resolved struct {
	ItemID         uint64
	TypeID         id.Type
	Quantity       uint64
	RootLocationID uint64
	RootKind       RootKind
	Category       Category
	Reason         Reason // set when Category is Unresolved
}

// Label is the category with the reason of an unresolved one: "eligible", "unresolved:cycle".
func (r Resolved) Label() string {
	if r.Category == Unresolved {
		return "unresolved:" + r.Reason.String()
	}
	return r.Category.String()
}

// StockGroup is the quantities of one type at one root place, split by category.
type StockGroup struct {
	RootLocationID                                                 uint64
	RootKind                                                       RootKind
	TypeID                                                         id.Type
	Eligible, Assembled, Fitted, Hold, NonTransferable, Unresolved uint64
}

// Total is every unit in the group, whatever its category.
func (g StockGroup) Total() uint64 {
	var n uint64
	for _, v := range []uint64{g.Eligible, g.Assembled, g.Fitted, g.Hold, g.NonTransferable, g.Unresolved} {
		n = satAdd(n, v)
	}
	return n
}

// ResolveStats says how many rows a sync resolved through the structure rule and how many stayed
// unresolved, with the flags behind them, so a log line can show whether the rule fires.
type ResolveStats struct {
	StructureRoots, MissingParent, UnknownFlag int
	// MissingParentFlags counts the flag of the last item of chains that stopped at a missing parent.
	MissingParentFlags map[string]int
	// UnknownFlags counts the unrecognised flags that caused an unknown-flag result.
	UnknownFlags map[string]int
}

// Equal compares two statistics; a nil map equals an empty one.
func (s ResolveStats) Equal(o ResolveStats) bool {
	return s.StructureRoots == o.StructureRoots && s.MissingParent == o.MissingParent && s.UnknownFlag == o.UnknownFlag &&
		maps.Equal(s.MissingParentFlags, o.MissingParentFlags) && maps.Equal(s.UnknownFlags, o.UnknownFlags)
}

// structureHangarFlag is the only flag that lets a missing parent stand as a structure root.
const structureHangarFlag = "Hangar"

type flagClass struct {
	category Category
	reason   Reason
}

var (
	fittedFlags = []string{"HiSlot", "MedSlot", "LoSlot", "RigSlot", "SubSystemSlot", "ServiceSlot", "FighterTube", "StructureFuel"}
	holdFlags   = []string{"Cargo", "DroneBay", "FleetHangar", "ShipHangar", "FrigateEscapeBay", "SubSystemBay", "QuafeBay", "CorpseBay",
		"BoosterBay", "MobileDepotHold", "ColonyResourcesHold", "MoonMaterialBay", "InfrastructureHangar", "ExpeditionHold"}
	blockedFlags = []string{"AutoFit", "Deliveries", "AssetSafety", "Impounded", "Implant", "Skill", "Wardrobe", "CorpDeliveries",
		"CapsuleerDeliveries", "HiddenModifiers", "StructureDeedBay"}
)

// flagCategory is where a flag puts a unit, ignoring what it sits inside.
func flagCategory(flag string) flagClass {
	switch {
	case flag == "Hangar" || flag == "Unlocked" || flag == "Locked":
		return flagClass{Eligible, ReasonNone}
	case slices.Contains(blockedFlags, flag):
		return flagClass{NonTransferable, ReasonNone}
	case slices.Contains(holdFlags, flag) || strings.HasPrefix(flag, "Specialized") || flag == "FighterBay":
		return flagClass{Hold, ReasonNone}
	}
	for _, p := range fittedFlags {
		if strings.HasPrefix(flag, p) {
			return flagClass{Fitted, ReasonNone}
		}
	}
	return flagClass{Unresolved, ReasonUnknownFlag}
}

// restriction is how strongly a category restricts what is inside it; only these carry down.
func restriction(c flagClass) int {
	switch c.category {
	case Unresolved:
		return 4
	case NonTransferable:
		return 3
	case Fitted:
		return 2
	case Hold:
		return 1
	}
	return 0
}

// usableAsIs are the SDE categories whose singletons in a hangar can be used as they are: modules,
// charges, blueprints, drones, subsystems and fighters. A module is a singleton only because it
// was unfitted or unpacked, and repackaging it is free; a blueprint cannot be packaged at all.
// Ships, deployables, structures and containers stay assembled (ADR 0030, "Assembled modules and
// blueprints").
var usableAsIs = []uint32{7, 8, 9, 18, 32, 87}

type walk struct {
	asset       Resolved
	byRule      bool
	missingFlag string
	unknownFlag string
}

// Resolve finds the root place and category of every row, in input order. It never loops: a chain
// is followed for at most MaxDepth hops and a repeated item ends it as a cycle. A type missing
// from categories is unknown and counts as assembled when it is a singleton in a hangar, never as
// usable.
func Resolve(rows []AssetRow, categories map[id.Type]uint32) ([]Resolved, ResolveStats) {
	index := make(map[uint64]int, len(rows))
	for i, r := range rows {
		if _, dup := index[r.ItemID]; !dup {
			index[r.ItemID] = i
		}
	}
	walks := make([]walk, len(rows))
	structures := map[uint64]bool{}
	for i := range rows {
		walks[i] = resolveOne(rows, index, categories, rows[i])
		if walks[i].byRule {
			structures[walks[i].asset.RootLocationID] = true
		}
	}
	stats := ResolveStats{MissingParentFlags: map[string]int{}, UnknownFlags: map[string]int{}}
	out := make([]Resolved, len(walks))
	for i, w := range walks {
		if w.byRule {
			stats.StructureRoots++
		}
		switch {
		case w.asset.Category == Unresolved && w.asset.Reason == ReasonMissingParent:
			stats.MissingParent++
			if w.missingFlag != "" {
				stats.MissingParentFlags[w.missingFlag]++
			}
			// An id accepted as a structure is one place: orphans under it join its group, still
			// unresolved and so never available.
			if structures[w.asset.RootLocationID] {
				w.asset.RootKind = RootOther
			}
		case w.asset.Category == Unresolved && w.asset.Reason == ReasonUnknownFlag:
			stats.UnknownFlag++
			if w.unknownFlag != "" {
				stats.UnknownFlags[w.unknownFlag]++
			}
		}
		out[i] = w.asset
	}
	return out, stats
}

func resolveOne(rows []AssetRow, index map[uint64]int, categories map[id.Type]uint32, start AssetRow) walk {
	class := flagCategory(start.Flag)
	var unknown string
	if class.reason == ReasonUnknownFlag {
		unknown = start.Flag
	}
	if class.category == Eligible && start.Singleton && !slices.Contains(usableAsIs, categories[start.TypeID]) {
		class = flagClass{Assembled, ReasonNone}
	}
	seen := []uint64{start.ItemID}
	current := start
	var byRule bool
	var missingFlag string
	var root uint64
	var kind RootKind
	var failure Reason
	for {
		if current.LocationKind != LocationItem {
			root = current.LocationID
			switch current.LocationKind {
			case LocationStation:
				kind = RootStation
			case LocationSolarSystem:
				kind = RootSolarSystem
			default:
				kind = RootOther
			}
			break
		}
		if slices.Contains(seen, current.LocationID) {
			root, failure = start.ItemID, ReasonCycle
			break
		}
		if len(seen) > MaxDepth {
			root, failure = current.LocationID, ReasonTooDeep
			break
		}
		pi, ok := index[current.LocationID]
		if !ok {
			// A corporation structure arrives as an item that is not in the character's own list.
			// Only a row the game says sits in a hangar proves the missing parent is a place; any
			// other flag leaves the chain unresolved.
			if current.Flag == structureHangarFlag {
				byRule = true
				root, kind = current.LocationID, RootOther
				break
			}
			missingFlag = current.Flag
			root, failure = current.LocationID, ReasonMissingParent
			break
		}
		parent := rows[pi]
		seen = append(seen, parent.ItemID)
		inherited := flagCategory(parent.Flag)
		if restriction(inherited) > restriction(class) {
			class = inherited
			if inherited.reason == ReasonUnknownFlag {
				unknown = parent.Flag
			}
		}
		current = parent
	}
	res := Resolved{ItemID: start.ItemID, TypeID: start.TypeID, Quantity: start.Quantity, RootLocationID: root, RootKind: kind, Category: class.category, Reason: class.reason}
	if failure != ReasonNone {
		res.RootKind, res.Category, res.Reason = RootMissing, Unresolved, failure
	}
	return walk{asset: res, byRule: byRule, missingFlag: missingFlag, unknownFlag: unknown}
}

// Group sums resolved assets per root place, root kind and type, ordered by place, kind and type.
func Group(resolved []Resolved) []StockGroup {
	type key struct {
		loc  uint64
		kind RootKind
		typ  id.Type
	}
	by := map[key]*StockGroup{}
	for _, a := range resolved {
		k := key{a.RootLocationID, a.RootKind, a.TypeID}
		g := by[k]
		if g == nil {
			g = &StockGroup{RootLocationID: a.RootLocationID, RootKind: a.RootKind, TypeID: a.TypeID}
			by[k] = g
		}
		slot := &g.Unresolved
		switch a.Category {
		case Eligible:
			slot = &g.Eligible
		case Assembled:
			slot = &g.Assembled
		case Fitted:
			slot = &g.Fitted
		case Hold:
			slot = &g.Hold
		case NonTransferable:
			slot = &g.NonTransferable
		}
		*slot = satAdd(*slot, a.Quantity)
	}
	out := make([]StockGroup, 0, len(by))
	for _, g := range by {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b StockGroup) int {
		switch {
		case a.RootLocationID != b.RootLocationID:
			return cmpU(a.RootLocationID, b.RootLocationID)
		case a.RootKind != b.RootKind:
			return int(a.RootKind) - int(b.RootKind)
		}
		return cmpU(uint64(a.TypeID), uint64(b.TypeID))
	})
	return out
}

func cmpU(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
