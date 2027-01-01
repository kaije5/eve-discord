package app_test

// L03 T6c: the default hubs resolved against a catalog that the real SDE import wrote. The export is
// a controlled server serving synthetic tables of the real shape: every station is named
// "system - owner" by the import, and Jita has two stations with the same such name. A fake catalog
// with invented names hid that mismatch in T6b; here the names come out of the import itself.

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func TestTheDefaultHubsResolveAgainstACatalogTheSDEImportWrote(t *testing.T) {
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := newSDEWorld(t, "WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true", "COLONIES__ENABLED", "true", "INDUSTRY__ENABLED", "true",
		"CONTRACTS__ENABLED", "true", "LOGISTICS__ENABLED", "true", "PLANNING__ENABLED", "true")
	w.sde.set(func() {
		w.sde.bodies["mapRegions"] = []byte(strings.Join([]string{
			`{"regionID":10000002,"name":{"en":"The Forge"}}`, `{"regionID":10000043,"name":{"en":"Domain"}}`,
			`{"regionID":10000032,"name":{"en":"Sinq Laison"}}`, `{"regionID":10000030,"name":{"en":"Heimatar"}}`,
			`{"regionID":10000042,"name":{"en":"Metropolis"}}`}, "\n") + "\n")
		w.sde.bodies["mapSolarSystems"] = []byte(strings.Join([]string{
			`{"solarSystemID":30000142,"regionID":10000002,"name":{"en":"Jita"}}`,
			`{"solarSystemID":30002187,"regionID":10000043,"name":{"en":"Amarr"}}`,
			`{"solarSystemID":30002659,"regionID":10000032,"name":{"en":"Dodixie"}}`,
			`{"solarSystemID":30002510,"regionID":10000030,"name":{"en":"Rens"}}`,
			`{"solarSystemID":30002053,"regionID":10000042,"name":{"en":"Hek"}}`}, "\n") + "\n")
		w.sde.bodies["npcCorporations"] = []byte(strings.Join([]string{
			`{"corporationID":1000035,"name":{"en":"Caldari Navy"}}`, `{"corporationID":1000086,"name":{"en":"Emperor Family"}}`,
			`{"corporationID":1000148,"name":{"en":"Federation Navy"}}`, `{"corporationID":1000049,"name":{"en":"Brutor Tribe"}}`,
			`{"corporationID":1000129,"name":{"en":"Outer Ring Excavations"}}`}, "\n") + "\n")
		w.sde.bodies["stationOperations"] = []byte(`{"operationID":14,"operationName":{"en":"Assembly Plant"}}` + "\n")
		// Two Jita stations share the name "Jita - Caldari Navy Assembly Plant"; 60003757 is not a default hub.
		w.sde.bodies["npcStations"] = []byte(strings.Join([]string{
			`{"stationID":60003757,"ownerID":1000035,"operationID":14,"solarSystemID":30000142,"useOperationName":true}`,
			`{"stationID":60003760,"ownerID":1000035,"operationID":14,"solarSystemID":30000142,"useOperationName":true}`,
			`{"stationID":60008494,"ownerID":1000086,"operationID":14,"solarSystemID":30002187,"useOperationName":false}`,
			`{"stationID":60011866,"ownerID":1000148,"operationID":14,"solarSystemID":30002659,"useOperationName":false}`,
			`{"stationID":60004588,"ownerID":1000049,"operationID":14,"solarSystemID":30002510,"useOperationName":false}`,
			`{"stationID":60005686,"ownerID":1000129,"operationID":14,"solarSystemID":30002053,"useOperationName":false}`}, "\n") + "\n")
	})
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the import", func() bool { return w.release(t) == "R1" && w.runs(t, "succeeded") == 1 })

	// The import wrote real-shaped names, with the Jita twins alike: no name can tell them apart.
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_stations WHERE name = 'Jita - Caldari Navy Assembly Plant'`); n != 2 {
		t.Fatalf("the two Jita stations share a name: %d", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_stations WHERE name LIKE 'Jita IV%'`); n != 0 {
		t.Fatalf("the import never writes in-game names: %d", n)
	}

	const workspace = "0123456789abcdef0123456789abcdef"
	w.sql(t, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, workspace)
	got, err := w.r.PlanningTrees().Settings(context.Background(), actors.For(t, workspace))
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{60003760, 60008494, 60011866, 60004588, 60005686}
	if !reflect.DeepEqual(got.Hubs, want) || got.ValuationHub != 60003760 {
		t.Fatalf("defaults %+v, want hubs %v valued at Jita 60003760", got, want)
	}
}
