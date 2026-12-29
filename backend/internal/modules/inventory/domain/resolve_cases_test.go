package domain_test

import (
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type assetJSON struct {
	ItemID       string `json:"item_id"`
	TypeID       uint32 `json:"type_id"`
	Quantity     uint64 `json:"quantity"`
	LocationID   string `json:"location_id"`
	LocationType string `json:"location_type"`
	Flag         string `json:"flag"`
	Singleton    bool   `json:"singleton"`
}

type resolvedJSON struct {
	ItemID         string `json:"item_id"`
	RootLocationID string `json:"root_location_id"`
	RootKind       string `json:"root_kind"`
	Category       string `json:"category"`
}

type groupJSONCase struct {
	LocationID      string `json:"location_id"`
	RootKind        string `json:"root_kind"`
	TypeID          uint32 `json:"type_id"`
	Eligible        uint64 `json:"eligible"`
	Assembled       uint64 `json:"assembled"`
	Fitted          uint64 `json:"fitted"`
	Hold            uint64 `json:"hold"`
	NonTransferable uint64 `json:"non_transferable"`
	Unresolved      uint64 `json:"unresolved"`
}

type statsJSON struct {
	StructureRoots     int            `json:"structure_roots"`
	MissingParent      int            `json:"missing_parent"`
	UnknownFlag        int            `json:"unknown_flag"`
	MissingParentFlags map[string]int `json:"missing_parent_flags"`
	UnknownFlags       map[string]int `json:"unknown_flags"`
}

type resolutionFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Cases      []struct {
		Name       string            `json:"name"`
		Categories map[string]uint32 `json:"categories"`
		Assets     []assetJSON       `json:"assets"`
		Expected   []resolvedJSON    `json:"expected"`
		Groups     *[]groupJSONCase  `json:"groups"`
		Stats      *statsJSON        `json:"stats"`
	} `json:"cases"`
}

func u64(t *testing.T, s string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatalf("%q is not an id", s)
	}
	return v
}

func locationKind(t *testing.T, s string) domain.LocationKind {
	t.Helper()
	switch s {
	case "station":
		return domain.LocationStation
	case "solar_system":
		return domain.LocationSolarSystem
	case "item":
		return domain.LocationItem
	case "other":
		return domain.LocationOther
	}
	t.Fatalf("unknown location type %q", s)
	return 0
}

func TestSharedResolutionCases(t *testing.T) {
	var f resolutionFile
	cases.Load(t, "cases/inventory-resolution/resolution.json", &f)
	if len(f.Cases) < 25 {
		t.Fatalf("only %d cases", len(f.Cases))
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			rows := make([]domain.AssetRow, 0, len(c.Assets))
			for _, a := range c.Assets {
				rows = append(rows, domain.AssetRow{ItemID: u64(t, a.ItemID), TypeID: id.Type(a.TypeID), Quantity: a.Quantity,
					LocationID: u64(t, a.LocationID), LocationKind: locationKind(t, a.LocationType), Flag: a.Flag, Singleton: a.Singleton})
			}
			cat := map[id.Type]uint32{}
			for k, v := range c.Categories {
				cat[id.Type(u64(t, k))] = v
			}
			resolved, stats := domain.Resolve(rows, cat)
			if len(resolved) != len(rows) {
				t.Fatalf("resolved %d of %d rows", len(resolved), len(rows))
			}
			byItem := map[uint64]domain.Resolved{}
			for _, r := range resolved {
				byItem[r.ItemID] = r
			}
			for _, want := range c.Expected {
				got, ok := byItem[u64(t, want.ItemID)]
				if !ok {
					t.Fatalf("item %s not resolved", want.ItemID)
				}
				if got.RootLocationID != u64(t, want.RootLocationID) || got.RootKind.String() != want.RootKind || got.Label() != want.Category {
					t.Errorf("item %s: root %d %s %s, want %s %s %s", want.ItemID, got.RootLocationID, got.RootKind, got.Label(), want.RootLocationID, want.RootKind, want.Category)
				}
			}
			if c.Groups != nil {
				got := domain.Group(resolved)
				if len(got) != len(*c.Groups) {
					t.Fatalf("%d groups, want %d: %+v", len(got), len(*c.Groups), got)
				}
				for i, w := range *c.Groups {
					g := got[i]
					want := domain.StockGroup{RootLocationID: u64(t, w.LocationID), RootKind: g.RootKind, TypeID: id.Type(w.TypeID),
						Eligible: w.Eligible, Assembled: w.Assembled, Fitted: w.Fitted, Hold: w.Hold, NonTransferable: w.NonTransferable, Unresolved: w.Unresolved}
					if g.RootKind.String() != w.RootKind || g != want {
						t.Errorf("group %d: %+v, want %+v (%s)", i, g, want, w.RootKind)
					}
				}
			}
			if c.Stats != nil {
				want := domain.ResolveStats{StructureRoots: c.Stats.StructureRoots, MissingParent: c.Stats.MissingParent, UnknownFlag: c.Stats.UnknownFlag,
					MissingParentFlags: c.Stats.MissingParentFlags, UnknownFlags: c.Stats.UnknownFlags}
				if !stats.Equal(want) {
					t.Errorf("stats %+v, want %+v", stats, want)
				}
			}
		})
	}
}
