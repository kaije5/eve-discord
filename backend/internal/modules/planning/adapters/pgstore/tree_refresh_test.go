package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

const elsewhere = uint64(60_000_009)

func groupAt(loc uint64, t id.Type, free uint64) application.FreeGroup {
	return application.FreeGroup{Key: inventory.GroupKey{Source: source(), LocationID: loc, TypeID: t}, Free: free}
}

func TestRefreshGivesBuildStockPickAndReceiptPositions(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	// Stock: the minerals are at the build location, the shared part only elsewhere, the rare bit
	// nowhere. The same free units are what the goals read through the availability port.
	r.inv.set(mineral, 30)
	r.groups.set(mineral, groupAt(home, mineral, 30), groupAt(elsewhere, mineral, 50))
	r.groups.set(shared, groupAt(elsewhere, shared, 12))
	created, err := r.trees.Create(ctx, r.a, spec(true))
	if err != nil {
		t.Fatal(err)
	}
	// One rare bit of the two arrived on a trip the pilot confirmed.
	ov := must(r.svc.Overview(ctx, r.a))
	h := goalOf(t, ov, hull)
	l := line(t, h, rareBit)
	r.trips.set("trip-line-1", application.RequirementRef(h.ID, l.LineNo, l.Revision), rareBit, 2, 1)

	v, err := r.trees.Get(ctx, r.a, created.ID)
	if err != nil {
		t.Fatal(err)
	}

	m := nodeOf(t, v, mineral)
	if p := m.Position; p == nil || p.NeededNow != 16 || p.StillToBuy != 0 {
		t.Fatalf("the minerals at the build location cover the need of both parents: %+v", m.Position)
	}
	if len(m.Stock.Picks) != 1 || m.Stock.Picks[0].Key.LocationID != home || m.Stock.Picks[0].Units != 16 || !m.Stock.Picks[0].Counts {
		t.Fatalf("the build location is picked first and counts: %+v", m.Stock.Picks)
	}
	s := nodeOf(t, v, shared)
	if len(s.Stock.Picks) != 1 || s.Stock.Picks[0].Key.LocationID != elsewhere || s.Stock.Picks[0].Units != 12 || s.Stock.Picks[0].Counts {
		t.Fatalf("stock elsewhere is advice and is never claimed: %+v", s.Stock.Picks)
	}
	if p := s.Position; p == nil || p.NeededNow != 0 || p.StillToBuy != 12 {
		t.Fatalf("stock elsewhere does not reduce what is still to buy: %+v", s.Position)
	}
	rb := nodeOf(t, v, rareBit)
	if p := rb.Position; p == nil || p.Received != 1 || p.NeededNow != 1 || p.StillToBuy != 1 {
		t.Fatalf("a delivered trip line is a receipt: %+v", rb.Position)
	}
	if len(rb.Stock.Picks) != 0 {
		t.Fatalf("nothing to pick: %+v", rb.Stock.Picks)
	}
	c := nodeOf(t, v, component)
	if p := c.Position; p == nil || p.ToBuild != 2 || p.NeededNow != 0 {
		t.Fatalf("a part the child goal builds is to_build: %+v", p)
	}
	if nodeOf(t, v, hull).Position != nil {
		t.Fatal("the root has no parent line")
	}
}
