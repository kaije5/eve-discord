package pgstore_test

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// stations are invented ids for the five default hubs; the real ones come from the SDE by name.
var stations = map[string]uint64{
	"Jita IV - Moon 4": 61_000_001, "Amarr VIII (Oris)": 61_000_002, "Dodixie IX - Moon 20": 61_000_003,
	"Rens VI - Moon 8": 61_000_004, "Hek VIII - Moon 12": 61_000_005,
}

// catalog is the SDE station search: a case-blind "contains" match, as the market catalog does it,
// so planning has to keep only the names that start with what it asked for.
type catalog struct {
	mu    sync.Mutex
	names map[string][]application.StationHit
	down  error
	asked []string
}

func fullCatalog() *catalog {
	c := &catalog{names: map[string][]application.StationHit{}}
	for n, id := range stations {
		c.names[n] = []application.StationHit{{ID: id, Name: n + " - Some Station"}}
	}
	return c
}

func (c *catalog) FindStations(_ context.Context, name string) ([]application.StationHit, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, name)
	if c.down != nil {
		return nil, c.down
	}
	return c.names[name], nil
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

func ids(names ...string) []uint64 {
	var out []uint64
	for _, n := range names {
		out = append(out, stations[n])
	}
	return out
}

func TestAWorkspaceWithNoSavedHubsGetsTheFiveTradeHubsFoundByName(t *testing.T) {
	c := fullCatalog()
	r := withCatalog(t, c)
	ctx := context.Background()
	got, err := r.trees.Settings(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	want := ids("Jita IV - Moon 4", "Amarr VIII (Oris)", "Dodixie IX - Moon 20", "Rens VI - Moon 8", "Hek VIII - Moon 12")
	if !reflect.DeepEqual(got.Hubs, want) || got.ValuationHub != stations["Jita IV - Moon 4"] || got.HaulingRate != nil {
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

func TestAHubNameThatIsMissingOrAmbiguousIsLeftOutNeverGuessed(t *testing.T) {
	c := fullCatalog()
	delete(c.names, "Amarr VIII (Oris)") // not in this SDE
	c.names["Rens VI - Moon 8"] = []application.StationHit{
		{ID: 1, Name: "Rens VI - Moon 8 - Brutor Tribe Treasury"}, {ID: 2, Name: "Rens VI - Moon 8 - Another Corp"}}
	c.names["Hek VIII - Moon 12"] = []application.StationHit{
		{ID: 3, Name: "Not Hek VIII - Moon 12 - a name that only contains it"}, {ID: stations["Hek VIII - Moon 12"], Name: "hek viii - moon 12 - lower case"}}
	r := withCatalog(t, c)
	got, err := r.trees.Settings(context.Background(), r.a)
	if err != nil {
		t.Fatal(err)
	}
	if want := ids("Jita IV - Moon 4", "Dodixie IX - Moon 20", "Hek VIII - Moon 12"); !reflect.DeepEqual(got.Hubs, want) {
		t.Fatalf("hubs %v, want %v", got.Hubs, want)
	}
}

func TestWithoutJitaTheFirstHubValuesOwnedStockAndWithNoHubNothingIsSaved(t *testing.T) {
	c := fullCatalog()
	delete(c.names, "Jita IV - Moon 4")
	r := withCatalog(t, c)
	got, err := r.trees.Settings(context.Background(), r.a)
	if err != nil || got.ValuationHub != stations["Amarr VIII (Oris)"] {
		t.Fatalf("%+v %v", got, err)
	}

	empty := &catalog{names: map[string][]application.StationHit{}}
	r = withCatalog(t, empty)
	for i := 0; i < 2; i++ {
		got, err = r.trees.Settings(context.Background(), r.a)
		if err != nil || len(got.Hubs) != 0 || got.ValuationHub != 0 {
			t.Fatalf("an SDE with none of the names has no hubs: %+v %v", got, err)
		}
	}
	if n := empty.asks(); n != 2*len(application.DefaultHubNames()) {
		t.Fatalf("nothing was saved, so every read asks again: %d asks", n)
	}
	// Once the SDE has the stations the next read saves them.
	for n, id := range stations {
		empty.names[n] = []application.StationHit{{ID: id, Name: n}}
	}
	if got, err = r.trees.Settings(context.Background(), r.a); err != nil || len(got.Hubs) != 5 {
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
	c := fullCatalog()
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
	c := &catalog{names: map[string][]application.StationHit{
		"Jita IV - Moon 4": {{ID: hubA, Name: "Jita IV - Moon 4 - x"}}, "Amarr VIII (Oris)": {{ID: hubB, Name: "Amarr VIII (Oris) - y"}}}}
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

func TestTheDefaultNamesAreTheFiveTradeHubsOfTheSpec(t *testing.T) {
	names := application.DefaultHubNames()
	if len(names) != 5 || !strings.HasPrefix(names[0], "Jita") {
		t.Fatalf("%v", names)
	}
	for i, want := range []string{"Jita", "Amarr", "Dodixie", "Rens", "Hek"} {
		if !strings.HasPrefix(names[i], want+" ") {
			t.Fatalf("%d: %q", i, names[i])
		}
	}
}
