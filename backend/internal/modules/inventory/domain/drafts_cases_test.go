package domain_test

import (
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type draftGroupJSON struct {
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

type characterGroupJSON struct {
	Character string         `json:"character"`
	Group     draftGroupJSON `json:"group"`
}

type draftFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Cases      []struct {
		Name           string               `json:"name"`
		Current        []characterGroupJSON `json:"current"`
		Previous       []characterGroupJSON `json:"previous"`
		PreviousExists []string             `json:"previous_exists"`
		Manual         []struct {
			LocationID string `json:"location_id"`
			TypeID     uint32 `json:"type_id"`
			Quantity   uint64 `json:"quantity"`
		} `json:"manual"`
		Reserved []groupJSON `json:"reserved_groups"`
		Expect   []struct {
			Source          string `json:"source"`
			LocationID      string `json:"location_id"`
			TypeID          uint32 `json:"type_id"`
			Class           string `json:"class"`
			Eligible        uint64 `json:"eligible"`
			Assembled       uint64 `json:"assembled"`
			Fitted          uint64 `json:"fitted"`
			Hold            uint64 `json:"hold"`
			NonTransferable uint64 `json:"non_transferable"`
			Unresolved      uint64 `json:"unresolved"`
			EligibleChange  *int64 `json:"eligible_change"`
		} `json:"expect"`
	} `json:"cases"`
}

func characterGroups(t *testing.T, in []characterGroupJSON) []domain.CharacterGroup {
	var out []domain.CharacterGroup
	for _, c := range in {
		kind, ok := domain.ParseRootKind(c.Group.RootKind)
		if !ok {
			t.Fatalf("root kind %q", c.Group.RootKind)
		}
		out = append(out, domain.CharacterGroup{Character: id.NewCharacter(u64(t, c.Character)), Group: domain.StockGroup{
			RootLocationID: u64(t, c.Group.LocationID), RootKind: kind, TypeID: id.Type(c.Group.TypeID), Eligible: c.Group.Eligible,
			Assembled: c.Group.Assembled, Fitted: c.Group.Fitted, Hold: c.Group.Hold, NonTransferable: c.Group.NonTransferable, Unresolved: c.Group.Unresolved}})
	}
	return out
}

func TestSharedDraftCases(t *testing.T) {
	var f draftFile
	cases.Load(t, "cases/inventory-console/drafts.json", &f)
	if len(f.Cases) < 7 {
		t.Fatalf("only %d cases", len(f.Cases))
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			in := domain.DraftInput{Current: characterGroups(t, c.Current), Previous: characterGroups(t, c.Previous), PreviousExists: map[id.Character]bool{}}
			for _, p := range c.PreviousExists {
				in.PreviousExists[id.NewCharacter(u64(t, p))] = true
			}
			for _, m := range c.Manual {
				in.Manual = append(in.Manual, domain.ManualStock{LocationID: u64(t, m.LocationID), TypeID: id.Type(m.TypeID), Quantity: m.Quantity})
			}
			for _, g := range c.Reserved {
				in.Reserved = append(in.Reserved, g.key(t))
			}
			got := domain.BuildDrafts(in)
			if len(got) != len(c.Expect) {
				t.Fatalf("%d drafts, want %d: %+v", len(got), len(c.Expect), got)
			}
			for i, w := range c.Expect {
				g := got[i]
				src, err := inventory.ParseSource(w.Source)
				if err != nil {
					t.Fatal(err)
				}
				wantKey := inventory.GroupKey{Source: src, LocationID: u64(t, w.LocationID), TypeID: id.Type(w.TypeID)}
				if g.Key.Compare(wantKey) != 0 {
					t.Fatalf("draft %d is %v, want %v", i, g.Key, wantKey)
				}
				if g.Class.String() != w.Class {
					t.Errorf("draft %d class %s, want %s", i, g.Class, w.Class)
				}
				counts := [6]uint64{g.Group.Eligible, g.Group.Assembled, g.Group.Fitted, g.Group.Hold, g.Group.NonTransferable, g.Group.Unresolved}
				if counts != [6]uint64{w.Eligible, w.Assembled, w.Fitted, w.Hold, w.NonTransferable, w.Unresolved} {
					t.Errorf("draft %d counts %v, want %+v", i, counts, w)
				}
				if (g.EligibleChange == nil) != (w.EligibleChange == nil) || (g.EligibleChange != nil && *g.EligibleChange != *w.EligibleChange) {
					t.Errorf("draft %d change %v, want %v", i, deref64(g.EligibleChange), deref64(w.EligibleChange))
				}
			}
		})
	}
}

func deref64(p *int64) string {
	if p == nil {
		return "null"
	}
	return strconv.FormatInt(*p, 10)
}
