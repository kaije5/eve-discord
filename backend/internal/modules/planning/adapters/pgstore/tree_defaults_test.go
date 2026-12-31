package pgstore_test

import (
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// The five default hubs by station id: the stations of the real catalog (the SDE names them
// "system - owner", so a name cannot tell them apart; Jita has two stations named alike).
const (
	jitaStation    = uint64(60_003_760)
	amarrStation   = uint64(60_008_494)
	dodixieStation = uint64(60_011_866)
	rensStation    = uint64(60_004_588)
	hekStation     = uint64(60_005_686)
	jitaOtherPlant = uint64(60_003_757) // same "Jita - Caldari Navy Assembly Plant" name as jitaStation
)

// catalog is the set of NPC station ids of the static data. Only ids are asked of it.
type catalog struct {
	mu    sync.Mutex
	known map[uint64]bool
	down  error
	asked []uint64
}

// realShapeCatalog holds the five default hubs and the twin of the Jita station, with a few others.
func realShapeCatalog() *catalog {
	c := &catalog{known: map[uint64]bool{}}
	for _, id := range []uint64{jitaOtherPlant, jitaStation, amarrStation, dodixieStation, rensStation, hekStation, 60_000_004} {
		c.known[id] = true
	}
	return c
}

func (c *catalog) HasStation(_ context.Context, id uint64) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, id)
	if c.down != nil {
		return false, c.down
	}
	return c.known[id], nil
}

func (c *catalog) asks() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.asked)
}

func withCatalog(t *testing.T, c application.HubCatalog) *treeRig {
	t.Helper()
	r := setupTrees(t)
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Catalog = c })
	return r
}

func TestAWorkspaceWithNoSavedHubsGetsTheFiveTradeHubsByStationId(t *testing.T) {
	c := realShapeCatalog()
	r := withCatalog(t, c)
	ctx := context.Background()
	got, err := r.trees.Settings(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{jitaStation, amarrStation, dodixieStation, rensStation, hekStation}
	if !reflect.DeepEqual(got.Hubs, want) || got.ValuationHub != jitaStation || got.HaulingRate != nil {
		t.Fatalf("%+v", got)
	}
	// The row is saved when it is first made: later reads do not ask the catalog again, and the
	// pilot's own change replaces it.
	asked := c.asks()
	if again, err := r.trees.Settings(ctx, r.a); err != nil || !reflect.DeepEqual(again, got) || c.asks() != asked {
		t.Fatalf("second read: %+v %v, asked %d then %d", again, err, asked, c.asks())
	}
	if _, err := r.trees.SetSettings(ctx, r.a, application.HubSettings{Hubs: []uint64{hubB}, ValuationHub: hubB}); err != nil {
		t.Fatal(err)
	}
	if s, _ := r.trees.Settings(ctx, r.a); !reflect.DeepEqual(s.Hubs, []uint64{hubB}) {
		t.Fatalf("a saved choice is never replaced by the defaults: %+v", s)
	}
	// Each workspace has its own row.
	if other, err := r.trees.Settings(ctx, r.b); err != nil || !reflect.DeepEqual(other.Hubs, want) {
		t.Fatalf("another workspace: %+v %v", other, err)
	}
}

func TestAHubIdMissingFromTheCatalogIsSkippedAndTheOthersStillSave(t *testing.T) {
	c := realShapeCatalog()
	delete(c.known, amarrStation) // not in this SDE release
	delete(c.known, rensStation)
	r := withCatalog(t, c)
	got, err := r.trees.Settings(context.Background(), r.a)
	if err != nil {
		t.Fatalf("a missing hub is no error: %v", err)
	}
	if want := []uint64{jitaStation, dodixieStation, hekStation}; !reflect.DeepEqual(got.Hubs, want) {
		t.Fatalf("hubs %v, want %v", got.Hubs, want)
	}
}

func TestWithoutJitaTheFirstHubValuesOwnedStockAndWithNoHubNothingIsSaved(t *testing.T) {
	c := realShapeCatalog()
	delete(c.known, jitaStation) // its twin stays: only the fixed id counts, never a name or a neighbour
	r := withCatalog(t, c)
	got, err := r.trees.Settings(context.Background(), r.a)
	if err != nil || got.ValuationHub != amarrStation || got.Hubs[0] != amarrStation || len(got.Hubs) != 4 {
		t.Fatalf("%+v %v", got, err)
	}

	empty := &catalog{known: map[uint64]bool{jitaOtherPlant: true}}
	r = withCatalog(t, empty)
	for i := 0; i < 2; i++ {
		got, err = r.trees.Settings(context.Background(), r.a)
		if err != nil || len(got.Hubs) != 0 || got.ValuationHub != 0 {
			t.Fatalf("an SDE with none of the stations has no hubs: %+v %v", got, err)
		}
	}
	if n := empty.asks(); n != 2*len(application.DefaultHubStations()) {
		t.Fatalf("nothing was saved, so every read asks again: %d asks", n)
	}
	// Once the SDE has the stations the next read saves them.
	for _, id := range application.DefaultHubStations() {
		empty.known[id] = true
	}
	if got, err = r.trees.Settings(context.Background(), r.a); err != nil || len(got.Hubs) != 5 || got.ValuationHub != jitaStation {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDefaultsNeverReplaceWhatThePilotSaved(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	def := application.HubSettings{Hubs: []uint64{hubA}, ValuationHub: hubA}
	if made, err := r.store.PutDefaultSettings(ctx, r.a.Workspace(), def, r.clk.Now()); err != nil || !made {
		t.Fatalf("the first default is made: %v %v", made, err)
	}
	r.twoHubs() // the pilot saves a choice after the defaults
	if made, err := r.store.PutDefaultSettings(ctx, r.a.Workspace(), def, r.clk.Now()); err != nil || made {
		t.Fatalf("a row that exists is kept: %v %v", made, err)
	}
	if s, _ := r.trees.Settings(ctx, r.a); !reflect.DeepEqual(s.Hubs, []uint64{hubA, hubB}) {
		t.Fatalf("%+v", s)
	}
}

func TestACatalogThatFailsFailsTheReadInsteadOfShowingNoHubs(t *testing.T) {
	c := realShapeCatalog()
	r := withCatalog(t, c)
	ctx := context.Background()
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Catalog = &catalog{down: errDown} })
	if _, err := r.trees.Settings(ctx, r.b); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("settings: %v", err)
	}
	if _, err := r.trees.Get(ctx, r.a, v.ID); err != nil {
		t.Fatalf("a workspace with a saved row never asks the catalog: %v", err)
	}
	if _, err := r.trees.Preview(ctx, r.b, spec(true)); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("a preview with the catalog down must fail, not price nothing: %v", err)
	}
}

func TestATreeIsPricedAndHeldAtTheDefaultHubs(t *testing.T) {
	c := &catalog{known: map[uint64]bool{hubA: true, hubB: true}}
	r := setupTrees(t)
	ctx := context.Background()
	// A tree made before the catalog was wired holds no markets: no hubs yet.
	old := must(r.trees.Create(ctx, r.a, spec(true)))
	if len(r.hubs.holdHub[old.ID]) != 0 {
		t.Fatalf("no hubs, no markets: %v", r.hubs.holdHub[old.ID])
	}
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Catalog = c })
	r.ladder(t, hubA, component, fresh(), []market.DepthLevel{lv(t, 80_000, 10)}, nil)
	got := nodeOf(t, must(r.trees.Get(ctx, r.a, old.ID)), component)
	if len(got.Offers) != 2 || got.Offers[0].Hub != hubA || got.Offers[1].Hub != hubB {
		t.Fatalf("one offer per default hub: %+v", got.Offers)
	}
	for _, b := range got.Verdict.Blocks {
		if b.Why == domain.BlockNoHub {
			t.Fatalf("hubs exist now: %+v", got.Verdict.Blocks)
		}
	}
	// Saving the defaults registered the markets of the tree that already existed.
	if h := r.hubs.holdHub[old.ID]; !reflect.DeepEqual(h, []uint64{hubA, hubB}) {
		t.Fatalf("held at %v", h)
	}
}

func TestTheDefaultStationsAreTheFiveTradeHubsOfTheSpecJitaFirst(t *testing.T) {
	want := []uint64{60003760, 60008494, 60011866, 60004588, 60005686} // Jita, Amarr, Dodixie, Rens, Hek
	if got := application.DefaultHubStations(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if application.JitaStation != 60003760 {
		t.Fatal(application.JitaStation)
	}
}
