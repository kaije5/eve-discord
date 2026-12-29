package domain

import (
	"slices"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// LocationClass is what the stock page shows a place as.
type LocationClass uint8

const (
	ClassStation LocationClass = iota + 1
	ClassSolarSystem
	ClassOther
	ClassMissing
)

func (c LocationClass) String() string {
	switch c {
	case ClassStation:
		return "station"
	case ClassSolarSystem:
		return "solar_system"
	case ClassOther:
		return "other"
	case ClassMissing:
		return "missing"
	}
	return "unknown"
}

// ClassOf is the class of a stored root kind.
func ClassOf(k RootKind) LocationClass {
	switch k {
	case RootStation:
		return ClassStation
	case RootSolarSystem:
		return ClassSolarSystem
	case RootMissing:
		return ClassMissing
	}
	return ClassOther
}

// CharacterGroup is one group of one character's snapshot.
type CharacterGroup struct {
	Character id.Character
	Group     StockGroup
}

// ManualStock is a quantity the owner entered by hand at a place.
type ManualStock struct {
	LocationID uint64
	TypeID     id.Type
	Quantity   uint64
}

// DraftInput is what the overview is built from.
type DraftInput struct {
	// Current and Previous are the groups of the latest and of the previous complete snapshot.
	Current, Previous []CharacterGroup
	// PreviousExists lists the characters that have a previous snapshot to compare with.
	PreviousExists map[id.Character]bool
	Manual         []ManualStock
	// Reserved are groups that carry a reservation; one that no snapshot lists still has a line.
	Reserved []inventory.GroupKey
}

// Draft is one line being built: counts by category, before names and availability are attached.
type Draft struct {
	Key   inventory.GroupKey
	Class LocationClass
	Group StockGroup
	// EligibleChange is the change of usable stock since the previous snapshot; nil when there is
	// nothing to compare with.
	EligibleChange *int64
}

func signed(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}

func satSub(a, b int64) int64 {
	d := a - b
	if (b > 0 && d > a) || (b < 0 && d < a) {
		if b > 0 {
			return -1 << 63
		}
		return 1<<63 - 1
	}
	return d
}

// BuildDrafts builds one draft per (source, place, type), ordered by key. A group that was in the
// previous snapshot and is not in the latest one is listed at zero when usable stock actually
// dropped; a group that disappeared without eligible stock has nothing to show, but a reservation
// on it still does.
func BuildDrafts(in DraftInput) []Draft {
	drafts := map[inventory.GroupKey]*Draft{}
	for _, c := range in.Current {
		key := inventory.GroupKey{Source: inventory.CharacterSource(c.Character), LocationID: c.Group.RootLocationID, TypeID: c.Group.TypeID}
		d := &Draft{Key: key, Class: ClassOf(c.Group.RootKind), Group: c.Group}
		if in.PreviousExists[c.Character] {
			ch := signed(c.Group.Eligible)
			d.EligibleChange = &ch
		}
		drafts[key] = d
	}
	for _, p := range in.Previous {
		key := inventory.GroupKey{Source: inventory.CharacterSource(p.Character), LocationID: p.Group.RootLocationID, TypeID: p.Group.TypeID}
		if d, ok := drafts[key]; ok {
			if d.EligibleChange != nil {
				ch := satSub(*d.EligibleChange, signed(p.Group.Eligible))
				d.EligibleChange = &ch
			}
			continue
		}
		if p.Group.Eligible == 0 {
			continue
		}
		gone := StockGroup{RootLocationID: p.Group.RootLocationID, RootKind: p.Group.RootKind, TypeID: p.Group.TypeID}
		ch := -signed(p.Group.Eligible)
		drafts[key] = &Draft{Key: key, Class: ClassOf(p.Group.RootKind), Group: gone, EligibleChange: &ch}
	}
	for _, m := range in.Manual {
		key := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: m.LocationID, TypeID: m.TypeID}
		drafts[key] = &Draft{Key: key, Class: ClassOther,
			Group: StockGroup{RootLocationID: m.LocationID, RootKind: RootOther, TypeID: m.TypeID, Eligible: m.Quantity}}
	}
	for _, key := range in.Reserved {
		if _, ok := drafts[key]; !ok {
			drafts[key] = &Draft{Key: key, Class: ClassOther, Group: StockGroup{RootLocationID: key.LocationID, RootKind: RootOther, TypeID: key.TypeID}}
		}
	}
	out := make([]Draft, 0, len(drafts))
	for _, d := range drafts {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b Draft) int { return a.Key.Compare(b.Key) })
	return out
}
