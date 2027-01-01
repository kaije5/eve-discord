package app_test

// L04 T8: the profit finder routes over the real application: sessions, the anti-forgery token, one
// workspace never seeing another's rows, lists or settings, the formula label on every row, and
// every answer checked against the OpenAPI description. A row that is ranked, with skills, prices
// and realized sales behind it, is the acceptance run of T10; here the rows come from owned
// blueprints with no skills scope, so they are never ranked and the tests read their shape.

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const profit = "/api/v1/planning/profit"

// profitRoutes are the routes of the finder, read from the inventory so a route added there
// without a check here fails this test.
func profitRoutes(t *testing.T) [][2]string {
	t.Helper()
	f, err := os.Open(filepath.Join(cases.Root(t), "http", "routes.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out [][2]string
	for _, r := range rows[1:] {
		if strings.HasPrefix(r[1], profit) {
			out = append(out, [2]string{r[0], r[1]})
		}
	}
	return out
}

type profitRow struct {
	ProductID uint32   `json:"product_id"`
	Group     string   `json:"group"`
	Reasons   []string `json:"reasons"`
	Formula   string   `json:"formula"`
	Label     string   `json:"label"`
	Watched   bool     `json:"watched"`
	Owned     bool     `json:"owned"`
	CanBuild  bool     `json:"can_build"`
	Lines     []struct {
		TypeID uint32 `json:"type_id"`
	} `json:"lines"`
}

type profitList struct {
	Configured bool        `json:"configured"`
	Formula    string      `json:"formula"`
	Label      string      `json:"label"`
	Ranked     []profitRow `json:"ranked"`
	Unranked   []profitRow `json:"unranked"`
	Dismissed  []profitRow `json:"dismissed"`
}

func (l profitList) all() []profitRow {
	return append(append(append([]profitRow{}, l.Ranked...), l.Unranked...), l.Dismissed...)
}

func (l profitList) row(product uint32) (profitRow, bool) {
	for _, r := range l.all() {
		if r.ProductID == product {
			return r, true
		}
	}
	return profitRow{}, false
}

func (w *buildWorld) profitList(t *testing.T, u user) profitList {
	t.Helper()
	status, raw := w.call(t, "GET", profit, "", u)
	if status != 200 {
		t.Fatalf("list: %d %s", status, raw)
	}
	var l profitList
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatal(err)
	}
	for _, r := range l.all() {
		if r.Formula != "not_yet_checked" || r.Label != industry.FormulaUncheckedLabel {
			t.Fatalf("a row without the formula label: %+v", r)
		}
	}
	return l
}

func (w *buildWorld) expect(t *testing.T, want int, method, path, body string, u user) string {
	t.Helper()
	status, raw := w.call(t, method, path, body, u)
	if status != want {
		t.Fatalf("%s %s %s: %d %s (want %d)", method, path, body, status, raw, want)
	}
	return raw
}

// ownObserved gives the pilot's character the three Hulk blueprints as ESI lists them (originals),
// which is what the finder reads; own gives the facility profile.
func (w *buildWorld) ownObserved(t *testing.T, u user) {
	t.Helper()
	for i, bp := range []int{hulkBP, hullPartBP, componentBP} {
		w.sql(t, `INSERT INTO industry_character_blueprints (workspace_id, character_id, item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level)
VALUES ($1, $2, $3, $4, $5, 'Hangar', -1, -1, 0, 0)`, u.workspace, u.pilot.Character, 7_000+i, bp, planHome)
	}
}

func profitSettings(version int, extra string) string {
	return fmt.Sprintf(`{"objective":"profit_per_hour","basis":"instant","batch_runs":10,"hubs":["%d"],"valuation_hub":"%d","build":null,`+
		`"facility_profile":"Home","min_margin_bp":null,"exposure_cap":null%s,"version":%d}`, jita, jita, extra, version)
}

func TestTheProfitFinderRoutesNeedASessionAndTheTokenNeverShowAnotherWorkspaceAndMatchTheOpenAPIFile(t *testing.T) {
	w := newBuildWorld(t, true)
	a := w.signIn(t, pilot(90000401, "Alpha"))
	b := w.signIn(t, pilot(90000402, "Bravo"))
	w.own(t, a)
	w.ownObserved(t, a)
	w.books()
	spec := specOf(t)

	routes := profitRoutes(t)
	if len(routes) != 11 {
		t.Fatalf("the inventory lists %d finder routes, this test was written for 11: %v", len(routes), routes)
	}
	for _, r := range routes {
		method := r[0]
		path := strings.NewReplacer("{product}", "1230", "{blueprint}", "810001").Replace(r[1])
		anon := map[string]string{"Origin": origin, "Content-Type": "application/json"}
		resp := w.do(t, method, path, anon)
		raw := body(t, resp)
		if resp.StatusCode != 401 {
			t.Fatalf("%s %s without a session: %d", method, path, resp.StatusCode)
		}
		checked(t, spec, method, path, 401, raw)
		if method != "GET" {
			resp := w.do(t, method, path, anon, a.session)
			raw := body(t, resp)
			if resp.StatusCode != 403 {
				t.Fatalf("%s %s without the token: %d %s", method, path, resp.StatusCode, raw)
			}
			checked(t, spec, method, path, 403, raw)
		}
	}

	// A new workspace has no hub: nothing is evaluated, and the formula label is already on the page.
	l := w.profitList(t, a)
	if l.Configured || len(l.all()) != 0 || l.Formula != "not_yet_checked" || l.Label != industry.FormulaUncheckedLabel {
		t.Fatalf("a new workspace: %+v", l)
	}
	w.expect(t, 400, "GET", profit+"?objective=best", "", a)
	w.expect(t, 400, "GET", profit+"/"+fmt.Sprint(hulk), "", a) // no hub yet: "Choose a hub first."

	// Settings: checked against the real catalog and the workspace's own profiles, with a version.
	w.expect(t, 200, "GET", profit+"/settings", "", a)
	bad := strings.Replace(profitSettings(0, ""), fmt.Sprint(jita), "60000001", 2)
	if raw := w.expect(t, 400, "PUT", profit+"/settings", bad, a); !strings.Contains(raw, `"rejected"`) {
		t.Fatalf("an unknown hub: %s", raw)
	}
	if raw := w.expect(t, 400, "PUT", profit+"/settings", strings.Replace(profitSettings(0, ""), `"Home"`, `"Nowhere"`, 1), a); !strings.Contains(raw, `"rejected"`) {
		t.Fatalf("a profile the workspace does not have: %s", raw)
	}
	w.expect(t, 400, "PUT", profit+"/settings", `{"objective":"margin"}`, a)
	var saved struct {
		Version uint64 `json:"version"`
	}
	if err := json.Unmarshal([]byte(w.expect(t, 200, "PUT", profit+"/settings", profitSettings(0, ""), a)), &saved); err != nil || saved.Version != 1 {
		t.Fatalf("first save: %+v %v", saved, err)
	}
	if raw := w.expect(t, 409, "PUT", profit+"/settings", profitSettings(0, ""), a); !strings.Contains(raw, `"conflict"`) {
		t.Fatalf("a stale version: %s", raw)
	}
	w.expect(t, 200, "PUT", profit+"/settings", profitSettings(1, ""), a)
	// B never sees A's settings.
	if raw := w.expect(t, 200, "GET", profit+"/settings", "", b); !strings.Contains(raw, `"version":0`) || !strings.Contains(raw, `"hubs":[]`) {
		t.Fatalf("B sees A's settings: %s", raw)
	}

	// A's list: its three owned blueprints, each with the label and none ranked (no skills scope,
	// so no fee rate). B, with no hub and no blueprint, has nothing.
	l = w.profitList(t, a)
	if !l.Configured || len(l.Ranked) != 0 || len(l.all()) != 3 {
		t.Fatalf("A's list: %+v", l)
	}
	for _, p := range []uint32{hulk, hullPart, component} {
		if r, ok := l.row(p); !ok || !r.Owned || !r.CanBuild {
			t.Fatalf("A's row %d: %+v %v", p, r, ok)
		}
	}
	if lb := w.profitList(t, b); lb.Configured || len(lb.all()) != 0 {
		t.Fatalf("B's list: %+v", lb)
	}

	// One row in full; a product that is not A's row, or that is another workspace's, is not found.
	var one profitRow
	if err := json.Unmarshal([]byte(w.expect(t, 200, "GET", fmt.Sprintf("%s/%d", profit, hulk), "", a)), &one); err != nil || one.ProductID != hulk || len(one.Lines) == 0 || one.Label != industry.FormulaUncheckedLabel {
		t.Fatalf("the hulk row: %+v %v", one, err)
	}
	w.expect(t, 404, "GET", fmt.Sprintf("%s/%d", profit, pyerite), "", a)
	// B has no blueprint of its own: with a hub chosen, A's product is not found for B, and reads
	// exactly as one that never existed. Before a hub, B is told to choose one and learns nothing.
	w.expect(t, 400, "GET", fmt.Sprintf("%s/%d", profit, hulk), "", b)
	w.expect(t, 200, "PUT", profit+"/settings", strings.Replace(profitSettings(0, ""), `"Home"`, `null`, 1), b)
	w.expect(t, 404, "GET", fmt.Sprintf("%s/%d", profit, hulk), "", b)
	w.expect(t, 400, "GET", profit+"/0", "", a)

	// The watchlist: an item with no recipe is refused with its own code; an item with one is
	// listed for this workspace only.
	if raw := w.expect(t, 400, "POST", profit+"/watch", `{"product_id":1}`, a); !strings.Contains(raw, `"invalid_watch"`) {
		t.Fatalf("no recipe: %s", raw)
	}
	w.expect(t, 400, "POST", profit+"/watch", fmt.Sprintf(`{"product_id":%d,"assumed_me":11}`, hulk), a)
	if raw := w.expect(t, 200, "POST", profit+"/watch", fmt.Sprintf(`{"product_id":%d,"assumed_me":3,"assumed_te":6}`, hulk), a); !strings.Contains(raw, `"assumed_me":3`) {
		t.Fatalf("watch: %s", raw)
	}
	if r, _ := w.profitList(t, a).row(hulk); !r.Watched {
		t.Fatalf("the watched row: %+v", r)
	}
	if raw := w.expect(t, 200, "GET", profit+"/settings", "", b); strings.Contains(raw, fmt.Sprint(hulk)) {
		t.Fatalf("B sees A's watchlist: %s", raw)
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/watch/%d", profit, hulk), "", b) // B has none: not an error, A's stays
	if raw := w.expect(t, 200, "GET", profit+"/settings", "", a); !strings.Contains(raw, `"assumed_te":6`) {
		t.Fatalf("B's removal touched A's list: %s", raw)
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/watch/%d", profit, hulk), "", a)
	if r, _ := w.profitList(t, a).row(hulk); r.Watched {
		t.Fatalf("still watched: %+v", r)
	}

	// Hiding a blueprint takes its row away and the hidden list names it, so it can be shown again.
	w.expect(t, 200, "POST", profit+"/hidden", fmt.Sprintf(`{"blueprint_id":%d}`, hullPartBP), a)
	if _, ok := w.profitList(t, a).row(hullPart); ok {
		t.Fatal("a hidden blueprint still has a row")
	}
	if raw := w.expect(t, 200, "GET", profit+"/settings", "", a); !strings.Contains(raw, fmt.Sprintf(`"hidden":[%d]`, hullPartBP)) {
		t.Fatalf("the hidden list: %s", raw)
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/hidden/%d", profit, hullPartBP), "", a)
	if _, ok := w.profitList(t, a).row(hullPart); !ok {
		t.Fatal("the row did not come back")
	}

	// Dismiss and restore: only a product of the workspace's own list can be dismissed.
	w.expect(t, 404, "POST", profit+"/dismissed", fmt.Sprintf(`{"product_id":%d}`, hulk), b)
	w.expect(t, 200, "POST", profit+"/dismissed", fmt.Sprintf(`{"product_id":%d}`, hulk), a)
	if l := w.profitList(t, a); len(l.Dismissed) != 1 || l.Dismissed[0].ProductID != hulk {
		t.Fatalf("dismissed: %+v", l)
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/dismissed/%d", profit, hulk), "", a)
	if l := w.profitList(t, a); len(l.Dismissed) != 0 {
		t.Fatalf("restored: %+v", l)
	}

	// The seen mark writes once an hour, and only for a row of the workspace.
	seen := fmt.Sprintf("%s/%d/seen", profit, hulk)
	if raw := w.expect(t, 200, "POST", seen, "", a); !strings.Contains(raw, `"recorded":true`) {
		t.Fatalf("first mark: %s", raw)
	}
	if raw := w.expect(t, 200, "POST", seen, "", a); !strings.Contains(raw, `"recorded":false`) {
		t.Fatalf("second mark: %s", raw)
	}
	w.expect(t, 404, "POST", seen, "", b)
	if raw := w.expect(t, 200, "GET", fmt.Sprintf("%s/%d", profit, hulk), "", a); !strings.Contains(raw, `"last_seen":{`) {
		t.Fatalf("what was seen is in the detail: %s", raw)
	}
}
