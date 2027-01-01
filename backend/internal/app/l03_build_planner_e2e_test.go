package app_test

// L03 T10: the build planner acceptance scenario ("build 2 Hulks", design section 5) over the real
// modules: planning, industry, inventory, logistics and market data, with real PostgreSQL and Redis,
// a manual clock and a fake ESI that serves the hub order books. The flow goes through the HTTP
// routes (the session, the token and the contract file check every answer), never through the use
// cases. The data is invented: type ids, blueprints, prices and stock have the shape of a Hulk
// build, not its numbers; nothing here is SDE or market data.
//
// The tree (units 2, every blueprint owned at ME 0, so need = base x runs):
//
//	Hulk (910001, 1 per run)  needs 4 Hull part, 10 Component, 2 Reaction part, 1000 Tritanium
//	Hull part (910010)        needs 5 Component, 200 Tritanium
//	Component (910020)        needs 20 Tritanium, 5 Pyerite
//	Reaction part (910030)    has no recipe (reactions are not imported)
//
// so two Hulks need 8 Hull parts, 60 Component (20 for the Hulks, 40 for the Hull parts: one merged
// node), 4 Reaction parts, 4,800 Tritanium and 300 Pyerite.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

const (
	hulk      = 910001
	hullPart  = 910010
	component = 910020
	reaction  = 910030

	hulkBP      = 810001
	hullPartBP  = 810010
	componentBP = 810020

	domainRegion = 10000043
	amarr        = 60008494
	awayStation  = 60011800 // an NPC station that is not a default hub: the stock here is away from the hubs
	buildSystem  = 30000142
)

// ---- the fake ESI: hub order books

type order struct {
	station uint64
	buy     bool
	price   int64 // hundredths of ISK
	volume  int
}

// ladderESI serves the order books of (region, type) markets and a flat history. It can be taken
// down (503 for orders), which is how the tests make a price go stale.
type ladderESI struct {
	clk clock.Clock

	mu      sync.Mutex
	books   map[[2]uint32][]order
	version int
	down    bool
}

func newLadderESI(clk clock.Clock) *ladderESI {
	return &ladderESI{clk: clk, books: map[[2]uint32][]order{}, version: 1}
}

func (f *ladderESI) set(region, typ uint32, orders ...order) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.books[[2]uint32{region, typ}] = orders
	f.version++
}

func (f *ladderESI) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func (f *ladderESI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.UnixMilli(int64(f.clk.Now())).UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(refresh).Format(http.TimeFormat))
	h.Set("X-Pages", "1")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	region, _ := strconv.ParseUint(parts[1], 10, 32)
	switch parts[2] {
	case "orders":
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		typ, _ := strconv.ParseUint(r.URL.Query().Get("type_id"), 10, 32)
		etag := fmt.Sprintf(`"v%d"`, f.version)
		h.Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		var rows []string
		for i, o := range f.books[[2]uint32{uint32(region), uint32(typ)}] {
			rows = append(rows, fmt.Sprintf(`{"duration":90,"is_buy_order":%t,"issued":"2026-12-29T10:00:00Z","location_id":%d,"min_volume":1,"order_id":%d,"price":%s,"range":"region","system_id":%d,"type_id":%d,"volume_remain":%d,"volume_total":%d}`,
				o.buy, o.station, i+1, isk(o.price), buildSystem, typ, o.volume, o.volume))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	case "history":
		h.Set("ETag", `"history"`)
		var days []string
		for k := 1; k <= 10; k++ {
			days = append(days, fmt.Sprintf(`{"average":100.00,"date":%q,"highest":110.00,"lowest":90.00,"order_count":50,"volume":1000}`, now.AddDate(0, 0, -k).Format("2006-01-02")))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(days, ","))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- the world

type buildWorld struct {
	*planWorld
	ladders *ladderESI
}

// newBuildWorld is a plan world whose market data answers from the fake order books, with the two
// hubs of the fixture (Jita in The Forge, Amarr in Domain), the Hulk recipes and the cost data of a
// facility. Blueprints and the facility profile belong to a workspace; see own. With manual false
// the world runs on the wall clock (account deletion is confirmed in Discord, which signs with it).
func newBuildWorld(t *testing.T, manual bool, overrides ...string) *buildWorld {
	t.Helper()
	var pw *planWorld
	if manual {
		pw = newPlanWorld(t, overrides...)
	} else {
		pw = newWallClockPlanWorld(t, overrides...)
	}
	var clk clock.Clock = clock.System{}
	if pw.clk != nil {
		clk = pw.clk
	}
	w := &buildWorld{planWorld: pw, ladders: newLadderESI(clk)}
	pw.esi.serveMarkets(w.ladders)

	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge'), ($1, 'Domain', 'domain'), (10000032, 'Sinq Laison', 'sinq laison')`, domainRegion)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Amarr VIII (Oris)', 'amarr viii (oris)', $2),
		($3, 'Sinq Laison Depot', 'sinq laison depot', 10000032)`, amarr, domainRegion, awayStation)
	for _, ty := range []struct {
		id   int
		name string
	}{{hulk, "Test Hulk"}, {hullPart, "Test Hull Part"}, {component, "Test Component"}, {reaction, "Test Reaction Part"}, {pyerite, "Pyerite"}} {
		w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES ($1, $2, $3, 1, 10000, 6)
ON CONFLICT (type_id) DO NOTHING`, ty.id, ty.name, strings.ToLower(ty.name))
	}
	// The recipes the static data would hold, under the release that loaded them.
	w.sql(t, `INSERT INTO industry_sde_state (id, release_id, table_version, loaded_at, checked_at) VALUES (1, 'R1', 'v1', $1, $1)`, int64(w.now()))
	w.sql(t, `INSERT INTO industry_sde_recipes (blueprint_type_id, product_type_id, product_per_run, time_seconds) VALUES
		($1, $2, 1, 3600), ($3, $4, 1, 1800), ($5, $6, 1, 600)`, hulkBP, hulk, hullPartBP, hullPart, componentBP, component)
	for _, m := range [][3]int{
		{hulkBP, hullPart, 4}, {hulkBP, component, 10}, {hulkBP, reaction, 2}, {hulkBP, planBought, 1000},
		{hullPartBP, component, 5}, {hullPartBP, planBought, 200},
		{componentBP, planBought, 20}, {componentBP, pyerite, 5},
	} {
		w.sql(t, `INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity) VALUES ($1, $2, $3)`, m[0], m[1], m[2])
	}
	// What the cost loader would have stored a moment ago: a cost index and an adjusted price for
	// every material, so an install cost is a known, fresh figure.
	w.sql(t, `INSERT INTO industry_cost_indices (system_id, manufacturing_ppb) VALUES ($1, 35700000)`, buildSystem)
	for typ, price := range map[int]int{planBought: 500, pyerite: 600, hullPart: 2_000_000, component: 11_000, reaction: 110_000} {
		w.sql(t, `INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths) VALUES ($1, $2)`, typ, price)
	}
	w.sql(t, `INSERT INTO industry_cost_state (id, indices_observed_at, prices_observed_at, loaded_at) VALUES (1, $1, $1, $1)`, int64(w.now()))
	return w
}

// own gives a workspace the blueprints of the Hulk build and a facility profile.
func (w *buildWorld) own(t *testing.T, u user) {
	t.Helper()
	for i, b := range [][2]int{{hulkBP, hulk}, {hullPartBP, hullPart}, {componentBP, component}} {
		w.sql(t, `INSERT INTO industry_blueprints (blueprint_id, workspace_id, blueprint_type_id, product_type_id, product_per_run, kind, runs_remaining,
me_level, te_level, owner_character_id, recipe_version, created_at, updated_at) VALUES ($1, $2, $3, $4, 1, 'original', NULL, 0, 0, NULL, 'R1', 1, 1)`,
			fmt.Sprintf("%032x", 0xb100+i+int(u.pilot.Character%1000)*16), u.workspace, b[0], b[1])
	}
	w.sql(t, `INSERT INTO industry_facility_profiles (workspace_id, name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
material_modifiers_bp, time_modifiers_bp, is_npc_station) VALUES ($1, 'Home', $2, 100, 0, 0, '', '', true)`, u.workspace, buildSystem)
}

// books gives every hub market of the fixture its order book. Jita is cheaper for everything but
// the reaction part, which Amarr offers only two of (a ladder too short for the four needed).
func (w *buildWorld) books() {
	forge, dom := uint32(10000002), uint32(domainRegion)
	l := w.ladders
	l.set(forge, planBought, order{jita, false, 500, 100000}, order{jita, true, 400, 100000})
	l.set(forge, pyerite, order{jita, false, 600, 100000}, order{jita, true, 500, 100000})
	l.set(forge, component, order{jita, false, 10_000, 200}, order{jita, true, 9_000, 200})
	l.set(forge, hullPart, order{jita, false, 2_000_000, 50}, order{jita, true, 1_900_000, 50})
	l.set(forge, reaction, order{jita, false, 100_000, 10}, order{jita, true, 90_000, 10})
	l.set(forge, hulk, order{jita, false, 90_000_000, 5})
	l.set(dom, planBought, order{amarr, false, 550, 100000}, order{amarr, true, 450, 100000})
	l.set(dom, pyerite, order{amarr, false, 650, 100000})
	l.set(dom, component, order{amarr, false, 11_000, 200})
	l.set(dom, hullPart, order{amarr, false, 2_100_000, 50})
	l.set(dom, reaction, order{amarr, false, 120_000, 2})
	l.set(dom, hulk, order{amarr, false, 95_000_000, 5})
}

// ---- wire forms (the parts of the answers the scenario reads)

type figure struct {
	State    string   `json:"state"`
	Total    *string  `json:"total"`
	Unpriced string   `json:"unpriced"`
	Fresh    bool     `json:"fresh"`
	Reasons  []string `json:"reasons"`
}

type offer struct {
	HubID        string  `json:"hub_id"`
	Buy          figure  `json:"buy"`
	UnitsOffered string  `json:"units_offered"`
	Freshness    string  `json:"freshness"`
	AgeSeconds   *uint64 `json:"age_seconds"`
}

type position struct {
	Received        string `json:"received"`
	NeededNow       string `json:"needed_now"`
	ExpectedLocally string `json:"expected_locally"`
	StillToBuy      string `json:"still_to_buy"`
	ToBuild         string `json:"to_build"`
}

type node struct {
	TypeID    uint32    `json:"type_id"`
	Quantity  string    `json:"quantity"`
	Mode      string    `json:"mode"`
	Buildable bool      `json:"buildable"`
	Reason    *string   `json:"reason"`
	Runs      string    `json:"runs"`
	GoalID    *string   `json:"goal_id"`
	Position  *position `json:"position"`
	Stock     struct {
		Picks []struct {
			Source     string `json:"source"`
			LocationID string `json:"location_id"`
			Free       string `json:"free"`
			Units      string `json:"units"`
			Counts     bool   `json:"counts"`
			Override   bool   `json:"override"`
		} `json:"picks"`
	} `json:"stock"`
	CommittedNotOnTrip bool    `json:"committed_not_on_trip"`
	Build              figure  `json:"build"`
	Offers             []offer `json:"offers"`
	Verdict            struct {
		Mark   *string `json:"mark"`
		HubID  *string `json:"hub_id"`
		Blocks []struct {
			Side  string  `json:"side"`
			HubID *string `json:"hub_id"`
			Why   string  `json:"why"`
		} `json:"blocks"`
	} `json:"verdict"`
}

type treeView struct {
	ID      *string `json:"id"`
	Version *uint64 `json:"version"`
	Nodes   []node  `json:"nodes"`
}

func (v treeView) node(t *testing.T, typ uint32) node {
	t.Helper()
	for _, n := range v.Nodes {
		if n.TypeID == typ {
			return n
		}
	}
	t.Fatalf("no node of type %d in %d nodes", typ, len(v.Nodes))
	return node{}
}

func (v treeView) has(typ uint32) bool {
	for _, n := range v.Nodes {
		if n.TypeID == typ {
			return true
		}
	}
	return false
}

func (n node) offer(t *testing.T, hub uint64) offer {
	t.Helper()
	for _, o := range n.Offers {
		if o.HubID == strconv.FormatUint(hub, 10) {
			return o
		}
	}
	t.Fatalf("node %d has no offer for hub %d: %+v", n.TypeID, hub, n.Offers)
	return offer{}
}

func (n node) mark() string {
	if n.Verdict.Mark == nil {
		return ""
	}
	return *n.Verdict.Mark
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// call sends a request as a pilot, checks the answer against the OpenAPI description and returns
// the status and the body.
func (w *buildWorld) call(t *testing.T, method, path, body string, u user) (int, string) {
	t.Helper()
	status, raw := w.send(t, method, path, body, u)
	checked(t, specOf(t), method, strings.SplitN(path, "?", 2)[0], status, raw)
	return status, raw
}

func (w *buildWorld) tree(t *testing.T, method, path, body string, u user, want int) treeView {
	t.Helper()
	status, raw := w.call(t, method, path, body, u)
	if status != want {
		t.Fatalf("%s %s: %d %s (want %d)", method, path, status, raw, want)
	}
	var v treeView
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, raw)
	}
	return v
}

func (w *buildWorld) get(t *testing.T, tree string, u user) treeView {
	t.Helper()
	return w.tree(t, "GET", "/api/v1/planning/trees/"+tree, "", u, 200)
}

// waitPrices reads the tree until every hub offer of every part but the root has a fresh quote:
// market data collects in the background, so this is the one place the test waits for a loop.
func (w *buildWorld) waitPrices(t *testing.T, tree string, u user) treeView {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		v := w.get(t, tree, u)
		ready := len(v.Nodes) > 1
		for _, n := range v.Nodes[1:] {
			for _, o := range n.Offers {
				if o.Freshness != "fresh" {
					ready = false
				}
			}
		}
		if ready {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hub prices never became fresh: %+v", v.Nodes)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *buildWorld) treeSpec(units int, extra string) string {
	return fmt.Sprintf(`{"root_type_id":%d,"units":%d,"source":"manual","location_id":"%d"%s}`, hulk, units, planHome, extra)
}

func (w *buildWorld) planningRows(t *testing.T) (goals, trees, holders int) {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM planning_goals`), w.count(t, `SELECT COUNT(*) FROM planning_trees`),
		w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, 'planning:tree:')`)
}

func (w *buildWorld) manualStock(t *testing.T, u user, location, typ, qty int) {
	t.Helper()
	body := fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":%d}`, location, typ, qty)
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", body, u); status != 200 {
		t.Fatalf("manual stock: %d %s", status, raw)
	}
}

func (w *buildWorld) openTrip(t *testing.T, u user, trip string) (version uint64) {
	t.Helper()
	status, raw := w.call(t, "GET", "/api/v1/planning/open-trips", "", u)
	var out struct {
		Trips []struct {
			ID      string `json:"id"`
			Version uint64 `json:"version"`
		} `json:"trips"`
	}
	if status != 200 || json.Unmarshal([]byte(raw), &out) != nil {
		t.Fatalf("open trips: %d %s", status, raw)
	}
	for _, tr := range out.Trips {
		if tr.ID == trip {
			return tr.Version
		}
	}
	t.Fatalf("trip %s is not open: %s", trip, raw)
	return 0
}

func (w *buildWorld) accept(t *testing.T, treeID string, typ uint32, trip string, version uint64, u user) treeView {
	t.Helper()
	body := fmt.Sprintf(`{"trip":%q,"trip_version":%d,"hold":""}`, trip, version)
	return w.tree(t, "POST", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/accept", treeID, typ), body, u, 200)
}

type todayItems struct {
	Items []todayPlanningItem `json:"items"`
}

type todayPlanningItem struct {
	Key    string  `json:"key"`
	Source string  `json:"source"`
	Band   string  `json:"band"`
	Title  string  `json:"title"`
	Detail *string `json:"detail"`
	Link   string  `json:"link"`
}

// planningToday is the planning items of the pilot's Today page.
func (w *buildWorld) planningToday(t *testing.T, u user) []todayPlanningItem {
	t.Helper()
	status, raw := w.send(t, "GET", "/api/v1/today", "", u)
	var all todayItems
	if status != 200 || json.Unmarshal([]byte(raw), &all) != nil {
		t.Fatalf("today: %d %s", status, raw)
	}
	var out []todayPlanningItem
	for _, i := range all.Items {
		if i.Source == "planning" {
			out = append(out, i)
		}
	}
	return out
}

// ---- the scenario

func TestTheBuildPlannerAcceptanceScenarioBuild2HulksAcrossTheRealModules(t *testing.T) {
	w := newBuildWorld(t, true)
	ctx := context.Background()
	a := w.signIn(t, pilot(90000401, "Alpha"))
	b := w.signIn(t, pilot(90000402, "Bravo"))
	w.own(t, a)
	w.books()
	// Stock: a few Pyerite at the build location; Tritanium only elsewhere (advice, never needed now).
	w.manualStock(t, a, planHome, pyerite, 100)
	w.manualStock(t, a, amarr, planBought, 5000)
	w.manualStock(t, a, awayStation, planBought, 7000)

	// Step 1: one level, then every level, for two Hulks. A preview writes nothing and holds nothing.
	rootOnly := w.tree(t, "POST", "/api/v1/planning/trees/preview", w.treeSpec(2, ``), a, 200)
	if len(rootOnly.Nodes) != 5 || rootOnly.ID != nil || rootOnly.Version != nil {
		t.Fatalf("one level: %d nodes, id %v", len(rootOnly.Nodes), rootOnly.ID)
	}
	for typ, qty := range map[uint32]string{hullPart: "8", component: "20", reaction: "4", planBought: "2000"} {
		if n := rootOnly.node(t, typ); n.Quantity != qty || n.Mode != "buy" {
			t.Fatalf("one level, part %d: %+v", typ, n)
		}
	}
	if n := rootOnly.node(t, hulk); n.Mode != "build" || n.Runs != "2" {
		t.Fatalf("the root: %+v", n)
	}

	// Step 2: with prerequisites. The Component both the Hulk and the Hull part need is one node.
	all := w.tree(t, "POST", "/api/v1/planning/trees/preview", w.treeSpec(2, `,"build_all":true`), a, 200)
	first, rawFirst := w.call(t, "POST", "/api/v1/planning/trees/preview", w.treeSpec(2, `,"build_all":true`), a)
	second, rawSecond := w.call(t, "POST", "/api/v1/planning/trees/preview", w.treeSpec(2, `,"build_all":true`), a)
	if first != 200 || second != 200 || rawFirst != rawSecond {
		t.Fatalf("the same preview twice gave different trees (%d, %d):\n%s\n%s", first, second, rawFirst, rawSecond)
	}
	if len(all.Nodes) != 6 {
		t.Fatalf("with prerequisites: %d nodes: %+v", len(all.Nodes), all.Nodes)
	}
	for typ, want := range map[uint32][2]string{hullPart: {"8", "build"}, component: {"60", "build"}, planBought: {"4800", "buy"},
		pyerite: {"300", "buy"}, reaction: {"4", "buy"}} {
		if n := all.node(t, typ); n.Quantity != want[0] || n.Mode != want[1] {
			t.Fatalf("with prerequisites, part %d: %+v, want %v", typ, n, want)
		}
	}
	if n := all.node(t, reaction); n.Buildable || n.Reason == nil || *n.Reason != "no_recipe" {
		t.Fatalf("a part that needs reactions is a leaf marked no_recipe: %+v", n)
	}
	if goals, trees, holders := w.planningRows(t); goals != 0 || trees != 0 || holders != 0 {
		t.Fatalf("previews wrote %d goals, %d trees, %d holds", goals, trees, holders)
	}
	for _, n := range all.Nodes {
		if n.Position != nil || n.mark() != "" {
			t.Fatalf("a preview has no goal position and no collected price to rank: %+v", n)
		}
	}

	// Create: one goal per built node, leaves first, and one tree row. The markets are held.
	created := w.tree(t, "POST", "/api/v1/planning/trees", w.treeSpec(2, `,"build_all":true`), a, 201)
	if created.ID == nil || created.Version == nil {
		t.Fatalf("a created tree has an id and a version: %+v", created)
	}
	treeID := *created.ID
	goals, trees, holders := w.planningRows(t)
	if goals != 3 || trees != 1 || w.count(t, `SELECT COUNT(*) FROM planning_tree_goals`) != 3 {
		t.Fatalf("created %d goals and %d trees, want 3 and 1", goals, trees)
	}
	if holders == 0 || holders > 12 {
		t.Fatalf("the tree holds %d markets, want at least one and at most 2 regions x 6 types", holders)
	}
	order := map[uint32]int{}
	rows, err := w.conn.Query(ctx, `SELECT node_type_id, position FROM planning_tree_goals WHERE tree_id = $1`, treeID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ uint32
		var pos int
		if err := rows.Scan(&typ, &pos); err != nil {
			t.Fatal(err)
		}
		order[typ] = pos
	}
	rows.Close()
	if !(order[component] < order[hullPart] && order[hullPart] < order[hulk]) {
		t.Fatalf("goals are not leaves first: %v", order)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_lines WHERE policy = 'build'`); n != 3 {
		t.Fatalf("%d build lines, want Hulk->Hull part, Hulk->Component, Hull part->Component", n)
	}

	// Steps 3 and 4: stock, prices, build against buy.
	v := w.waitPrices(t, treeID, a)
	trit := v.node(t, planBought)
	if len(trit.Stock.Picks) != 1 || trit.Stock.Picks[0].LocationID != strconv.Itoa(awayStation) || trit.Stock.Picks[0].Counts || trit.Stock.Picks[0].Units != "4800" {
		t.Fatalf("Tritanium is held only away from the build location (the group with most free units covers it), which is advice: %+v", trit.Stock.Picks)
	}
	if p := trit.Position; p == nil || p.NeededNow != "0" || p.StillToBuy != "4800" || p.ToBuild != "0" {
		t.Fatalf("stock elsewhere never counts as needed now: %+v", p)
	}
	pyr := v.node(t, pyerite)
	if len(pyr.Stock.Picks) != 1 || !pyr.Stock.Picks[0].Counts || pyr.Stock.Picks[0].Units != "100" || pyr.Position.NeededNow != "100" || pyr.Position.StillToBuy != "200" {
		t.Fatalf("Pyerite at the build location is picked and counts: %+v %+v", pyr.Stock.Picks, pyr.Position)
	}
	// Every bought part's four amounts add up to its quantity.
	for _, n := range v.Nodes[1:] {
		if n.Mode != "buy" {
			continue
		}
		q, _ := strconv.ParseUint(n.Quantity, 10, 64)
		var sum uint64
		for _, s := range []string{n.Position.NeededNow, n.Position.ExpectedLocally, n.Position.StillToBuy, n.Position.ToBuild} {
			x, _ := strconv.ParseUint(s, 10, 64)
			sum += x
		}
		if sum != q {
			t.Fatalf("part %d: the amounts add up to %d, not %d: %+v", n.TypeID, sum, q, n.Position)
		}
	}
	tj, tm := trit.offer(t, jita), trit.offer(t, amarr)
	if tj.Buy.State != "complete" || tj.Buy.Total == nil || *tj.Buy.Total != "2400000" || tm.Buy.Total == nil || *tm.Buy.Total != "2640000" || tj.UnitsOffered != "100000" {
		t.Fatalf("Tritanium at the hubs (4800 x 5.00 and x 5.50): %+v %+v", tj, tm)
	}
	re := v.node(t, reaction)
	rj, rm := re.offer(t, jita), re.offer(t, amarr)
	if rj.Buy.State != "complete" || *rj.Buy.Total != "400000" || rm.Buy.State != "partial" || rm.Buy.Unpriced != "2" ||
		!contains(rm.Buy.Reasons, "ladder_too_short") || rm.Buy.Total != nil {
		t.Fatalf("a short ladder is partial, never extrapolated: %+v %+v", rj, rm)
	}
	if re.mark() != "" || re.Build.State != "unknown" {
		t.Fatalf("a part with no recipe has no build figure and is never ranked: %+v", re)
	}
	comp, hull := v.node(t, component), v.node(t, hullPart)
	for _, n := range []node{comp, hull} {
		if n.Build.State != "complete" || !n.Build.Fresh || n.Build.Total == nil {
			t.Fatalf("part %d build figure (materials and a known install cost): %+v", n.TypeID, n.Build)
		}
	}
	if comp.mark() != "buy" || comp.Verdict.HubID == nil || *comp.Verdict.HubID != strconv.Itoa(jita) {
		t.Fatalf("a Component costs 100.00 at Jita and more to build: %+v (build %+v)", comp.Verdict, comp.Build)
	}
	if hull.mark() != "build" {
		t.Fatalf("a Hull part costs 20,000.00 at Jita and far less to build: %+v (build %+v)", hull.Verdict, hull.Build)
	}

	// An override of the stock pick persists across refreshes, and a refresh changes nothing else.
	version := *v.Version
	picked := w.tree(t, "PUT", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/pick", treeID, planBought),
		fmt.Sprintf(`{"version":%d,"source":"manual","location_id":"%d"}`, version, amarr), a, 200)
	if *picked.Version <= version {
		t.Fatalf("a pick did not raise the tree version: %d -> %d", version, *picked.Version)
	}
	w.clk.Advance(time.Minute)
	for i := 0; i < 2; i++ {
		p := w.get(t, treeID, a).node(t, planBought).Stock.Picks
		if len(p) != 1 || !p[0].Override || p[0].LocationID != strconv.Itoa(amarr) || p[0].Counts || p[0].Units != "4800" {
			t.Fatalf("the override after refresh %d: %+v", i, p)
		}
	}

	// A stale figure: ESI stops answering and the quoted ladders age past the limit. They are still
	// shown, with their age, and no part is marked cheaper on them.
	w.ladders.setDown(true)
	w.clk.Advance(20 * time.Minute)
	stale := w.get(t, treeID, a)
	for _, typ := range []uint32{component, hullPart} {
		n := stale.node(t, typ)
		if n.mark() != "" {
			t.Fatalf("part %d is ranked on stale prices: %+v", typ, n.Verdict)
		}
		for _, o := range n.Offers {
			if o.Freshness != "stale" || o.AgeSeconds == nil || *o.AgeSeconds < 900 || o.Buy.State != "complete" || o.Buy.Fresh {
				t.Fatalf("part %d offer: %+v", typ, o)
			}
		}
		sawStaleBuy := false
		for _, bl := range n.Verdict.Blocks {
			sawStaleBuy = sawStaleBuy || (bl.Side == "buy" && bl.Why == "stale")
		}
		if !sawStaleBuy {
			t.Fatalf("part %d does not say the buy side is stale: %+v", typ, n.Verdict.Blocks)
		}
	}

	// A port that cannot answer fails the read. It shows no tree, no zero price and no cause.
	w.sql(t, `ALTER TABLE market_data_snapshot_locations RENAME TO market_data_snapshot_locations_away`)
	status, raw := w.call(t, "GET", "/api/v1/planning/trees/"+treeID, "", a)
	w.sql(t, `ALTER TABLE market_data_snapshot_locations_away RENAME TO market_data_snapshot_locations`)
	if status != 503 || !strings.Contains(raw, `"unavailable"`) || strings.Contains(raw, `"nodes"`) || strings.Contains(raw, "market_data") || strings.Contains(raw, "relation") {
		t.Fatalf("a failed price read: %d %s", status, raw)
	}
	w.sql(t, `ALTER TABLE industry_sde_recipes RENAME TO industry_sde_recipes_away`)
	status, raw = w.call(t, "GET", "/api/v1/planning/trees/"+treeID, "", a)
	w.sql(t, `ALTER TABLE industry_sde_recipes_away RENAME TO industry_sde_recipes`)
	if status != 503 || strings.Contains(raw, `"nodes"`) || strings.Contains(raw, "industry_") || strings.Contains(raw, "relation") {
		t.Fatalf("a failed recipe read: %d %s", status, raw)
	}
	if w.get(t, treeID, a).node(t, planBought).Quantity != "4800" {
		t.Fatal("the tree did not read again once the ports answered")
	}

	// Step 6: accept the Tritanium purchase onto an open trip. Three goals need it, so three
	// requirements ride on the trip; nobody typed a quantity or a type.
	trip := w.trip(t, a)
	tripVersion := w.openTrip(t, a, trip.ID)
	accepted := w.accept(t, treeID, planBought, trip.ID, tripVersion, a)
	got, err := w.r.Logistics().Get(ctx, w.act(t, a), trip.ID)
	if err != nil {
		t.Fatal(err)
	}
	perGoal := map[string]uint64{}
	for _, typ := range []uint32{component, hullPart, hulk} {
		perGoal[*accepted.node(t, typ).GoalID] = 0
	}
	if len(got.Lines) != 3 {
		t.Fatalf("the trip has %d lines, want one per goal that needs Tritanium: %+v", len(got.Lines), got.Lines)
	}
	var total uint64
	for _, l := range got.Lines {
		parts := strings.Split(l.RequirementRef, ":")
		if len(parts) != 4 || parts[0] != "planning" || l.TypeID != planBought {
			t.Fatalf("a trip line: %+v", l)
		}
		if _, ok := perGoal[parts[1]]; !ok || parts[3] != "1" {
			t.Fatalf("the reference names a goal of this tree at revision 1: %+v", l)
		}
		perGoal[parts[1]] += l.Quantity
		total += l.Quantity
	}
	if total != 4800 || perGoal[*accepted.node(t, component).GoalID] != 1200 || perGoal[*accepted.node(t, hullPart).GoalID] != 1600 || perGoal[*accepted.node(t, hulk).GoalID] != 2000 {
		t.Fatalf("quantities per goal: %v (total %d)", perGoal, total)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_suggestions WHERE status = 'committed' AND type_id = $1`, planBought); n != 3 {
		t.Fatalf("%d committed Tritanium suggestions, want 3", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("planning reserved %d holds", n)
	}

	// Repeating the accept, even with the version the pilot saw first, adds nothing. It still adds
	// nothing once the trip is under way, which logistics would otherwise refuse as a new line.
	replay := func(label string) {
		t.Helper()
		lines := w.count(t, `SELECT COUNT(*) FROM logistics_lines`)
		suggestions := w.count(t, `SELECT COUNT(*) FROM planning_suggestions`)
		w.accept(t, treeID, planBought, trip.ID, tripVersion, a)
		after, err := w.r.Logistics().Get(ctx, w.act(t, a), trip.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(after.Lines) != 3 || w.count(t, `SELECT COUNT(*) FROM logistics_lines`) != lines || w.count(t, `SELECT COUNT(*) FROM planning_suggestions`) != suggestions {
			t.Fatalf("%s: the replay changed something: %d lines", label, len(after.Lines))
		}
	}
	replay("a replay on an open trip")
	for _, l := range got.Lines {
		if _, err := w.r.Logistics().Collect(ctx, w.act(t, a), l.ID, 0, l.Quantity, logapp.Web); err != nil {
			t.Fatal(err)
		}
	}
	if under, _ := w.r.Logistics().Get(ctx, w.act(t, a), trip.ID); under.Phase == got.Phase {
		t.Fatalf("collecting did not move the trip on from %v", got.Phase)
	}
	replay("a replay on a trip that is under way")

	// Step 7: the trip delivers; the receipts count once however often the tree is read.
	for _, l := range got.Lines {
		if _, err := w.r.Logistics().Deliver(ctx, w.act(t, a), l.ID, 0, l.Quantity, logapp.Web); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		p := w.get(t, treeID, a).node(t, planBought).Position
		if p.Received != "4800" || p.StillToBuy != "0" || p.NeededNow != "4800" {
			t.Fatalf("after the delivery (look %d): %+v", i, p)
		}
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_receipts WHERE workspace_id = $1 AND source_kind = 'trip'`, a.workspace); n != 3 {
		t.Fatalf("%d trip receipts, want one per line", n)
	}

	// Step 5 and a commitment that goes out of date: the pilot buys the Components, then decides to
	// build them. Nothing the pilot committed is touched; Today says it is outdated.
	cur := w.get(t, treeID, a)
	flipped := w.tree(t, "PUT", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/mode", treeID, component), fmt.Sprintf(`{"version":%d,"mode":"buy"}`, *cur.Version), a, 200)
	if flipped.node(t, component).Mode != "buy" || flipped.node(t, component).GoalID != nil || flipped.has(pyerite) || flipped.node(t, component).Quantity != "60" ||
		flipped.node(t, planBought).Quantity != "3600" {
		t.Fatalf("flipping a Component to buy drops its subtree and the totals follow: %+v", flipped.Nodes)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE state = 'cancelled'`); n != 1 {
		t.Fatalf("%d cancelled goals, want the Component's", n)
	}
	trip2 := w.trip(t, a)
	w.accept(t, treeID, component, trip2.ID, w.openTrip(t, a, trip2.ID), a)
	t2, _ := w.r.Logistics().Get(ctx, w.act(t, a), trip2.ID)
	if len(t2.Lines) != 2 || t2.Lines[0].Quantity+t2.Lines[1].Quantity != 60 {
		t.Fatalf("the Component purchase: %+v", t2.Lines)
	}
	if items := w.planningToday(t, a); len(items) != 0 {
		t.Fatalf("nothing is outdated yet: %+v", items)
	}
	cur = w.get(t, treeID, a)
	rebuilt := w.tree(t, "PUT", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/mode", treeID, component), fmt.Sprintf(`{"version":%d,"mode":"build"}`, *cur.Version), a, 200)
	if rebuilt.node(t, component).Mode != "build" || rebuilt.node(t, component).GoalID == nil || !rebuilt.has(pyerite) {
		t.Fatalf("flipping a Component to build brings its subtree back: %+v", rebuilt.Nodes)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_suggestions WHERE status = 'committed' AND type_id = $1`, component); n != 2 {
		t.Fatalf("%d committed Component suggestions remain, want both", n)
	}
	if again, _ := w.r.Logistics().Get(ctx, w.act(t, a), trip2.ID); len(again.Lines) != 2 {
		t.Fatalf("the trip lost a line: %+v", again.Lines)
	}
	today := w.planningToday(t, a)
	if len(today) != 2 {
		t.Fatalf("Today shows %d planning items, want one outdated commitment per goal that bought Components: %+v", len(today), today)
	}
	for _, i := range today {
		if i.Band != "blocked" || !strings.HasSuffix(i.Key, ":outdated") || i.Link != "/app/planning" || i.Detail == nil || !strings.Contains(*i.Detail, "The plan now builds it") {
			t.Fatalf("the Today item: %+v", i)
		}
	}
	// What arrives still counts: the goods are received and nothing is left to build.
	for _, l := range t2.Lines {
		if _, err := w.r.Logistics().Collect(ctx, w.act(t, a), l.ID, 0, l.Quantity, logapp.Web); err != nil {
			t.Fatal(err)
		}
		if _, err := w.r.Logistics().Deliver(ctx, w.act(t, a), l.ID, 0, l.Quantity, logapp.Web); err != nil {
			t.Fatal(err)
		}
	}
	if p := w.get(t, treeID, a).node(t, component).Position; p.Received != "60" || p.ToBuild != "0" {
		t.Fatalf("goods that arrive after the flip still count: %+v", p)
	}

	// A foreign workspace sees none of it, and its own blueprints decide what it can build.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/v1/planning/trees/" + treeID, ``},
		{"PUT", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/mode", treeID, component), `{"version":1,"mode":"buy"}`},
		{"PUT", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/pick", treeID, planBought), fmt.Sprintf(`{"version":1,"source":"manual","location_id":"%d"}`, amarr)},
		{"POST", fmt.Sprintf("/api/v1/planning/trees/%s/nodes/%d/accept", treeID, planBought), fmt.Sprintf(`{"trip":%q,"trip_version":1}`, trip.ID)},
		{"POST", "/api/v1/planning/trees/" + treeID + "/cancel", `{"version":1}`},
	} {
		if status, raw := w.call(t, tc.method, tc.path, tc.body, b); status != 404 || !strings.Contains(raw, `"not_found"`) {
			t.Fatalf("%s %s as another workspace: %d %s", tc.method, tc.path, status, raw)
		}
	}
	if status, raw := w.call(t, "GET", "/api/v1/planning/trees", "", b); status != 200 || strings.Contains(raw, treeID) {
		t.Fatalf("another workspace's tree list: %d %s", status, raw)
	}
	if status, raw := w.call(t, "GET", "/api/v1/planning/open-trips", "", b); status != 200 || strings.Contains(raw, trip.ID) {
		t.Fatalf("another workspace's trips: %d %s", status, raw)
	}
	if status, raw := w.call(t, "POST", "/api/v1/planning/trees", w.treeSpec(2, `,"build_all":true`), b); status != 400 {
		t.Fatalf("another workspace owns no blueprint, so there is nothing to build: %d %s", status, raw)
	}
	if got := w.planningToday(t, b); len(got) != 0 {
		t.Fatalf("another workspace's Today: %+v", got)
	}

	// Cancelling releases the markets and leaves what the pilot committed.
	cur = w.get(t, treeID, a)
	pilotsOwn := func() string {
		// What the pilot committed, and what became of it: never rewritten by a cancel.
		rows, err := w.conn.Query(ctx, `SELECT suggestion_id || ':' || status FROM planning_suggestions WHERE status IN ('committed', 'fulfilled', 'missed', 'replanned') ORDER BY suggestion_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return strings.Join(out, ",")
	}
	before := pilotsOwn()
	if strings.Count(before, ":") < 5 {
		t.Fatalf("the scenario left %q for the cancel to leave alone", before)
	}
	w.tree(t, "POST", "/api/v1/planning/trees/"+treeID+"/cancel", fmt.Sprintf(`{"version":%d}`, *cur.Version), a, 200)
	if _, _, holders := w.planningRows(t); holders != 0 {
		t.Fatalf("a cancelled tree still holds %d markets", holders)
	}
	if after := pilotsOwn(); after != before {
		t.Fatalf("cancelling touched what the pilot committed:\n%s\n%s", before, after)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE state = 'active'`); n != 0 {
		t.Fatalf("%d goals of a cancelled tree are still active", n)
	}
	if g, _ := w.r.Logistics().Get(ctx, w.act(t, a), trip2.ID); len(g.Lines) != 2 {
		t.Fatalf("cancelling touched a trip line: %+v", g.Lines)
	}
}

// Deleting an account removes its trees and releases the markets they held; another workspace's
// tree stays whole. The wall clock is used because the deletion is confirmed in Discord, whose
// interactions are signed with the wall time.
func TestDeletingAnAccountRemovesItsBuildTreesAndReleasesTheirMarkets(t *testing.T) {
	w := newBuildWorld(t, false)
	a := w.signIn(t, pilot(90000411, "Alpha"))
	b := w.signIn(t, pilot(90000412, "Bravo"))
	w.own(t, a)
	w.own(t, b)
	w.books()
	ids := map[string]string{}
	for _, u := range []user{a, b} {
		v := w.tree(t, "POST", "/api/v1/planning/trees", w.treeSpec(2, `,"build_all":true`), u, 201)
		ids[u.workspace] = *v.ID
	}
	if _, trees, holders := w.planningRows(t); trees != 2 || holders == 0 {
		t.Fatalf("setup: %d trees, %d holds", trees, holders)
	}
	heldBy := func(tree string) int {
		return w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, $1)`, "planning:tree:"+tree+":")
	}
	if heldBy(ids[a.workspace]) == 0 || heldBy(ids[b.workspace]) == 0 {
		t.Fatal("each tree holds its own markets")
	}
	beforeB := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, b.workspace)

	w.discordLink(t, "3401", a.pilot)
	yes, _ := w.ask(t, "3401", "eve-delete-account")
	if text := w.press(t, "3401", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	// The deletion itself runs in the background after the confirmation.
	deadline := time.Now().Add(30 * time.Second)
	for w.count(t, `SELECT COUNT(*) FROM accounts_workspaces WHERE workspace_id = $1`, a.workspace) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the account was never deleted")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, tbl := range []string{"planning_trees", "planning_tree_goals", "planning_goals", "planning_tree_settings"} {
		if n := w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", a.workspace); n != 0 {
			t.Fatalf("%d rows of the deleted workspace remain in %s", n, tbl)
		}
	}
	if heldBy(ids[a.workspace]) != 0 {
		t.Fatal("the deleted workspace's tree still holds markets")
	}
	if heldBy(ids[b.workspace]) == 0 || w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, b.workspace) != beforeB {
		t.Fatal("the other workspace's tree was touched")
	}
	if status, _ := w.call(t, "GET", "/api/v1/planning/trees/"+ids[b.workspace], "", b); status != http.StatusOK {
		t.Fatalf("B's tree after A's deletion: %d", status)
	}
}
