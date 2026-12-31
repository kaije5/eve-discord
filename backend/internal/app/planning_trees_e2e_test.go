package app_test

// L03 T8: the build tree routes over the real application: sessions, the anti-forgery token, one
// workspace never seeing another's tree, trips, the facility profile setting against the real
// industry profiles, and every answer checked against the OpenAPI description. A tree itself is
// built and priced in the planning store tests; the acceptance run over every module is T10.

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/httpcontract"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const noSuchTree = "00000000000000000000000000000001"

// treeRoutes are the routes of the build planner, read from the inventory so a route added there
// without a check here fails this test.
func treeRoutes(t *testing.T) [][2]string {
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
		p := r[1]
		if strings.HasPrefix(p, "/api/v1/planning/trees") || p == "/api/v1/planning/open-trips" || p == "/api/v1/planning/settings" {
			out = append(out, [2]string{r[0], p})
		}
	}
	return out
}

func filled(path string) string {
	path = strings.ReplaceAll(path, "{tree}", noSuchTree)
	return strings.ReplaceAll(path, "{node}", "34")
}

func specOf(t *testing.T) *httpcontract.Spec {
	t.Helper()
	s, err := httpcontract.Load(filepath.Join(cases.Root(t), "http", "v1.openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// checked fails unless the answer is one the OpenAPI description allows for the request.
func checked(t *testing.T, spec *httpcontract.Spec, method, path string, status int, raw string) {
	t.Helper()
	var v any
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("%s %s: %d is not JSON: %v: %s", method, path, status, err, raw)
		}
	}
	if err := spec.ValidateResponse(method, path, status, v); err != nil {
		t.Fatalf("%s %s: %v\n%s", method, path, err, raw)
	}
}

func TestTheBuildTreeRoutesNeedASessionAndTheTokenAndNeverShowAnotherWorkspace(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000301, "Alpha"))
	spec := specOf(t)
	routes := treeRoutes(t)
	if len(routes) != 12 {
		t.Fatalf("the inventory lists %d build planner routes, this test was written for 12: %v", len(routes), routes)
	}
	for _, r := range routes {
		method, path := r[0], filled(r[1])
		if method == "DELETE" {
			path += "?version=1"
		}
		// A state-changing request without a session is refused before any route runs; with the
		// browser's origin it is the route's own session check that answers.
		anon := map[string]string{"Origin": origin, "Content-Type": "application/json"}
		if resp := w.do(t, method, path, anon); resp.StatusCode != 401 {
			t.Fatalf("%s %s without a session: %d", method, path, resp.StatusCode)
		} else {
			checked(t, spec, method, path, 401, body(t, resp))
		}
		if method != "GET" {
			if resp := w.do(t, method, path, nil); resp.StatusCode != 401 && resp.StatusCode != 403 {
				t.Fatalf("%s %s with no session and no origin: %d", method, path, resp.StatusCode)
			}
		}
		if method != "GET" {
			hdr := map[string]string{"Origin": origin, "Content-Type": "application/json"}
			resp := w.do(t, method, path, hdr, a.session)
			if resp.StatusCode != 403 {
				t.Fatalf("%s %s without the token: %d", method, path, resp.StatusCode)
			}
			checked(t, spec, method, path, 403, body(t, resp))
		}
	}
	// With the session and the token, a tree that does not exist (or is another workspace's, which
	// reads the same) is not found, and a malformed body is refused before anything runs.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/v1/planning/trees/" + noSuchTree, ""},
		{"PUT", "/api/v1/planning/trees/" + noSuchTree + "/nodes/34/mode", `{"version":1,"mode":"buy"}`},
		{"PUT", "/api/v1/planning/trees/" + noSuchTree + "/nodes/34/pick", `{"version":1,"source":"manual","location_id":"60003760"}`},
		{"DELETE", "/api/v1/planning/trees/" + noSuchTree + "/nodes/34/pick?version=1", ""},
		{"POST", "/api/v1/planning/trees/" + noSuchTree + "/cancel", `{"version":1}`},
	} {
		status, raw := w.send(t, tc.method, tc.path, tc.body, a)
		if status != 404 || !strings.Contains(raw, `"not_found"`) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, status, raw)
		}
		checked(t, spec, tc.method, tc.path, status, raw)
	}
	status, raw := w.send(t, "POST", "/api/v1/planning/trees", `{"root_type_id":1230}`, a)
	if status != 400 || !strings.Contains(raw, `"bad_request"`) {
		t.Fatalf("a tree with no units: %d %s", status, raw)
	}
	checked(t, spec, "POST", "/api/v1/planning/trees", status, raw)
	// A product nobody can build is refused with the tree's own code, not a server error.
	status, raw = w.send(t, "POST", "/api/v1/planning/trees", `{"root_type_id":1230,"units":1,"source":"manual","location_id":"60003760"}`, a)
	if status != 400 || strings.Contains(raw, "planning_") {
		t.Fatalf("a tree with no blueprint: %d %s", status, raw)
	}
	checked(t, spec, "POST", "/api/v1/planning/trees", status, raw)
}

func TestTheFacilityProfileSettingIsCheckedAgainstTheWorkspacesOwnProfiles(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000311, "Alpha"))
	b := w.signIn(t, pilot(90000312, "Bravo"))
	spec := specOf(t)
	for ws, name := range map[string]string{a.workspace: "Home", b.workspace: "Elsewhere"} {
		w.sql(t, `INSERT INTO industry_facility_profiles (workspace_id, name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
material_modifiers_bp, time_modifiers_bp, is_npc_station) VALUES ($1, $2, 30000142, 100, 0, 0, '', '', true)`, ws, name)
	}
	get := func(u user) (int, string) {
		resp := w.do(t, "GET", "/api/v1/planning/settings", nil, u.session)
		return resp.StatusCode, body(t, resp)
	}
	type settings struct {
		Hubs             []string `json:"hubs"`
		FacilityProfile  *string  `json:"facility_profile"`
		FacilityProfiles []string `json:"facility_profiles"`
	}
	read := func(u user) settings {
		status, raw := get(u)
		if status != 200 {
			t.Fatalf("settings: %d %s", status, raw)
		}
		checked(t, spec, "GET", "/api/v1/planning/settings", status, raw)
		var s settings
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Each workspace can choose only its own profiles, and sees no other.
	before := read(a)
	if len(before.FacilityProfiles) != 1 || before.FacilityProfiles[0] != "Home" || before.FacilityProfile != nil {
		t.Fatalf("A: %+v", before)
	}
	if s := read(b); len(s.FacilityProfiles) != 1 || s.FacilityProfiles[0] != "Elsewhere" {
		t.Fatalf("B: %+v", s)
	}
	put := func(u user, profile string) (int, string) {
		status, raw := w.send(t, "PUT", "/api/v1/planning/settings",
			`{"hubs":["60003760"],"valuation_hub":"60003760","hauling_rate":null,"facility_profile":`+profile+`}`, u)
		checked(t, spec, "PUT", "/api/v1/planning/settings", status, raw)
		return status, raw
	}
	if status, raw := put(a, `"Elsewhere"`); status != 400 || !strings.Contains(raw, `"rejected"`) {
		t.Fatalf("A chose B's profile: %d %s", status, raw)
	}
	// The first read made the default hubs (the static data names Jita); a refused save changes nothing.
	if s := read(a); s.FacilityProfile != nil || len(s.Hubs) != len(before.Hubs) {
		t.Fatalf("a refused save wrote something: %+v, was %+v", s, before)
	}
	if status, raw := put(a, `"Home"`); status != 200 {
		t.Fatalf("A chose its own: %d %s", status, raw)
	}
	if s := read(a); s.FacilityProfile == nil || *s.FacilityProfile != "Home" || len(s.Hubs) != 1 {
		t.Fatalf("A: %+v", s)
	}
	if s := read(b); s.FacilityProfile != nil {
		t.Fatalf("B sees A's choice: %+v", s)
	}
	if status, _ := put(a, `null`); status != 200 {
		t.Fatalf("clearing: %d", status)
	}
	if s := read(a); s.FacilityProfile != nil {
		t.Fatalf("not cleared: %+v", s)
	}
}

func TestOpenTripsAreTheWorkspacesOwnOnly(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000321, "Alpha"))
	b := w.signIn(t, pilot(90000322, "Bravo"))
	spec := specOf(t)
	tv := w.trip(t, a)
	list := func(u user) []struct {
		ID    string `json:"id"`
		Holds []struct {
			ID string `json:"id"`
		} `json:"holds"`
	} {
		resp := w.do(t, "GET", "/api/v1/planning/open-trips", nil, u.session)
		raw := body(t, resp)
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, raw)
		}
		checked(t, spec, "GET", "/api/v1/planning/open-trips", 200, raw)
		var out struct {
			Trips []struct {
				ID    string `json:"id"`
				Holds []struct {
					ID string `json:"id"`
				} `json:"holds"`
			} `json:"trips"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out.Trips
	}
	if got := list(a); len(got) != 1 || got[0].ID != tv.ID || len(got[0].Holds) != 1 {
		t.Fatalf("A: %+v", got)
	}
	if got := list(b); len(got) != 0 {
		t.Fatalf("B sees A's trip: %+v", got)
	}
	if resp := w.do(t, "GET", "/api/v1/planning/open-trips", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
}

func TestTheTreeListShowsOnlyThisWorkspacesTreesNewestFirst(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000331, "Alpha"))
	b := w.signIn(t, pilot(90000332, "Bravo"))
	spec := specOf(t)
	list := func(u user) []map[string]any {
		resp := w.do(t, "GET", "/api/v1/planning/trees", nil, u.session)
		raw := body(t, resp)
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, raw)
		}
		checked(t, spec, "GET", "/api/v1/planning/trees", 200, raw)
		var out struct {
			Trees []map[string]any `json:"trees"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out.Trees
	}
	if got := list(a); len(got) != 0 {
		t.Fatalf("a new workspace has no tree: %v", got)
	}
	insert := func(ws, tree string, root int, state string, at int64) {
		w.sql(t, `INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, location_id, state, version, created_at, updated_at)
VALUES ($1, $2, $3, 2, 'manual', 60003760, $4, 1, $5, $5)`, tree, ws, root, state, at)
	}
	insert(a.workspace, "0000000000000000000000000000000a", 1230, "cancelled", 1_000)
	insert(a.workspace, "0000000000000000000000000000000b", 1231, "active", 2_000)
	insert(b.workspace, "0000000000000000000000000000000c", 1232, "active", 3_000)
	got := list(a)
	if len(got) != 2 || got[0]["id"] != "0000000000000000000000000000000b" || got[1]["id"] != "0000000000000000000000000000000a" {
		t.Fatalf("A sees its own two, newest first: %v", got)
	}
	if got[0]["state"] != "active" || got[0]["goals"] != float64(0) || got[0]["source"] != "manual" || got[0]["location_id"] != "60003760" {
		t.Fatalf("the header: %v", got[0])
	}
	if only := list(b); len(only) != 1 || only[0]["id"] != "0000000000000000000000000000000c" {
		t.Fatalf("B sees only its own: %v", only)
	}
	if resp := w.do(t, "GET", "/api/v1/planning/trees", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
}

// T9b: the page shows names for ids. The routes read the catalog of the real application; the
// seeded catalog (planning_e2e_test.go) holds items, one station and one region.
func TestTheNameRoutesNeedASessionAnswerNullForUnknownIdsAndMatchTheOpenAPIFile(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000341, "Alpha"))
	spec := specOf(t)
	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge') ON CONFLICT DO NOTHING`)

	for _, p := range []string{"/api/v1/planning/names?types=34", "/api/v1/planning/names/search?kind=station&q=jita"} {
		resp := w.do(t, "GET", p, map[string]string{"Origin": origin})
		raw := body(t, resp)
		if resp.StatusCode != 401 {
			t.Fatalf("%s without a session: %d %s", p, resp.StatusCode, raw)
		}
		checked(t, spec, "GET", strings.SplitN(p, "?", 2)[0], 401, raw)
	}

	path := "/api/v1/planning/names?types=34,987654&stations=" + strconv.FormatUint(planHome, 10) + ",1000000000001&regions=10000002,5"
	resp := w.do(t, "GET", path, nil, a.session)
	raw := body(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	checked(t, spec, "GET", "/api/v1/planning/names", 200, raw)
	var got struct {
		Types, Stations, Regions map[string]*string
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if n := got.Types["34"]; n == nil || *n != "Tritanium" {
		t.Fatalf("type 34: %s", raw)
	}
	if n, ok := got.Types["987654"]; !ok || n != nil {
		t.Fatalf("an unknown type is null, not left out: %s", raw)
	}
	if n := got.Stations[strconv.FormatUint(planHome, 10)]; n == nil || *n != "Jita IV - Moon 4" {
		t.Fatalf("the station: %s", raw)
	}
	if n, ok := got.Stations["1000000000001"]; !ok || n != nil {
		t.Fatalf("a structure is null: %s", raw)
	}
	if n := got.Regions["10000002"]; n == nil || *n != "The Forge" {
		t.Fatalf("the region: %s", raw)
	}

	// A malformed id is refused with a stable code and no cause.
	resp = w.do(t, "GET", "/api/v1/planning/names?types=abc", nil, a.session)
	raw = body(t, resp)
	if resp.StatusCode != 400 || !strings.Contains(raw, `"bad_request"`) {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	checked(t, spec, "GET", "/api/v1/planning/names", 400, raw)

	// Search: a prefix finds the seeded station, the id is text, and a wildcard typed by the pilot
	// matches itself.
	resp = w.do(t, "GET", "/api/v1/planning/names/search?kind=station&q=JITA&limit=5", nil, a.session)
	raw = body(t, resp)
	checked(t, spec, "GET", "/api/v1/planning/names/search", resp.StatusCode, raw)
	if resp.StatusCode != 200 || !strings.Contains(raw, `{"id":"`+strconv.FormatUint(planHome, 10)+`","name":"Jita IV - Moon 4"}`) {
		t.Fatalf("station search: %d %s", resp.StatusCode, raw)
	}
	resp = w.do(t, "GET", "/api/v1/planning/names/search?kind=type&q=%25", nil, a.session)
	raw = body(t, resp)
	checked(t, spec, "GET", "/api/v1/planning/names/search", resp.StatusCode, raw)
	if resp.StatusCode != 200 || strings.TrimSpace(raw) != `{"hits":[]}` {
		t.Fatalf("a typed percent sign matches itself, not everything: %d %s", resp.StatusCode, raw)
	}
	resp = w.do(t, "GET", "/api/v1/planning/names/search?kind=type&q=trit", nil, a.session)
	raw = body(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(raw, `"name":"Tritanium"`) {
		t.Fatalf("item search: %d %s", resp.StatusCode, raw)
	}
}
