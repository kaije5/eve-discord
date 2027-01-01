package parity

import (
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/compare"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

// goOnlyRoutes are routes added after the Rust reference was retired (L03 and L04, ADR 0046 and 0047). No recorded
// Rust result exists for them and none can be made, so they have no parity scenario. Each names the
// Go test that proves it over the real application; the guard checks that the test exists and that
// the route has no scenario (a scenario would need a recorded result, and this list would be stale).
// Add a route here only for a change made after G08.
var goOnlyRoutes = func() map[string]string {
	const test = "internal/app/planning_trees_e2e_test.go: TestTheBuildTreeRoutesNeedASessionAndTheTokenAndNeverShowAnotherWorkspace"
	m := map[string]string{}
	for _, r := range []string{
		"POST /api/v1/planning/trees/preview",
		"POST /api/v1/planning/trees",
		"GET /api/v1/planning/trees/{tree}",
		"PUT /api/v1/planning/trees/{tree}/nodes/{node}/mode",
		"PUT /api/v1/planning/trees/{tree}/nodes/{node}/pick",
		"DELETE /api/v1/planning/trees/{tree}/nodes/{node}/pick",
		"POST /api/v1/planning/trees/{tree}/nodes/{node}/accept",
		"POST /api/v1/planning/trees/{tree}/cancel",
		"GET /api/v1/planning/open-trips",
		"GET /api/v1/planning/settings",
		"PUT /api/v1/planning/settings",
	} {
		m[r] = test
	}
	m["GET /api/v1/planning/trees"] = "internal/app/planning_trees_e2e_test.go: TestTheTreeListShowsOnlyThisWorkspacesTreesNewestFirst"
	const names = "internal/app/planning_trees_e2e_test.go: TestTheNameRoutesNeedASessionAnswerNullForUnknownIdsAndMatchTheOpenAPIFile"
	m["GET /api/v1/planning/names"] = names
	m["GET /api/v1/planning/names/search"] = names
	// L04 T8: the profit finder routes (ADR 0047).
	const finder = "internal/app/planning_profit_routes_e2e_test.go: TestTheProfitFinderRoutesNeedASessionAndTheTokenNeverShowAnotherWorkspaceAndMatchTheOpenAPIFile"
	for _, r := range []string{
		"GET /api/v1/planning/profit",
		"GET /api/v1/planning/profit/settings",
		"PUT /api/v1/planning/profit/settings",
		"POST /api/v1/planning/profit/watch",
		"DELETE /api/v1/planning/profit/watch/{product}",
		"POST /api/v1/planning/profit/hidden",
		"DELETE /api/v1/planning/profit/hidden/{blueprint}",
		"POST /api/v1/planning/profit/dismissed",
		"DELETE /api/v1/planning/profit/dismissed/{product}",
		"GET /api/v1/planning/profit/{product}",
		"POST /api/v1/planning/profit/{product}/seen",
	} {
		m[r] = finder
	}
	return m
}()

// TestEveryRouteIsCovered fails when a route of contracts/http/routes.csv has no scenario that
// names it, or a scenario names a route the inventory does not have.
func TestEveryRouteIsCovered(t *testing.T) {
	f, err := os.Open(filepath.Join(repoRoot(), "contracts", "http", "routes.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	inventory := map[string]string{}
	for _, r := range rows[1:] {
		inventory[r[0]+" "+r[1]] = r[2]
	}
	covered := map[string]bool{}
	for _, sc := range scenarios(t) {
		for _, c := range sc.Covers {
			if _, ok := inventory[c]; !ok {
				t.Errorf("scenario %q covers %q, which is not in routes.csv", sc.Name, c)
			}
			covered[c] = true
		}
	}
	var missing []string
	for route := range inventory {
		if !covered[route] && goOnlyRoutes[route] == "" {
			missing = append(missing, route)
		}
	}
	for route, proof := range goOnlyRoutes {
		file, name, _ := strings.Cut(proof, ": ")
		src, err := os.ReadFile(filepath.Join(repoRoot(), "backend", file))
		switch {
		case err != nil || !strings.Contains(string(src), "func "+name+"("):
			t.Errorf("the Go-only route %q names a test that does not exist: %s", route, proof)
		case covered[route]:
			t.Errorf("the Go-only route %q has a parity scenario now: take it off the list", route)
		}
		if _, ok := inventory[route]; !ok {
			t.Errorf("the Go-only route %q is not in routes.csv", route)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("%d routes have no parity scenario:\n%s", len(missing), strings.Join(missing, "\n"))
	}
}

// TestEveryModuleIsExercised fails when a module has no scenario. The two market modules have no
// route: market-alerts drives them from recorded market answers.
func TestEveryModuleIsExercised(t *testing.T) {
	all := scenarios(t)
	if _, ok := all["market-alerts"]; !ok {
		t.Error("no scenario drives market data and market alerts")
	}
	f, err := os.Open(filepath.Join(repoRoot(), "contracts", "http", "routes.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, _ := csv.NewReader(f).ReadAll()
	modules := map[string]bool{}
	for _, r := range rows[1:] {
		modules[r[2]] = false
	}
	for _, sc := range all {
		for _, c := range sc.Covers {
			for _, r := range rows[1:] {
				if r[0]+" "+r[1] == c {
					modules[r[2]] = true
				}
			}
		}
	}
	for m, ok := range modules {
		if !ok {
			t.Errorf("module %q has no scenario", m)
		}
	}
	for _, name := range []string{"disabled-modules", "disabled-features"} {
		if _, ok := all[name]; !ok {
			t.Errorf("scenario %q is missing: disabled-module answers are part of the contract", name)
		}
	}
}

// TestKnownGapsAreListedAndUsed fails when a gap named in the code or in the rules is not in the
// reviewed list, or when a listed gap names a scenario that does not exist.
func TestKnownGapsAreListedAndUsed(t *testing.T) {
	g, err := LoadGaps()
	if err != nil {
		t.Fatal(err)
	}
	all := scenarios(t)
	seen := map[string]bool{}
	for _, x := range g.Gaps {
		if seen[x.ID] || x.Summary == "" || x.Effect == "" || x.Disposition == "" {
			t.Errorf("gap %q is duplicated or incomplete", x.ID)
		}
		seen[x.ID] = true
		if x.Scenario == "" {
			if x.NotDemonstrated == "" {
				t.Errorf("gap %q has no scenario and does not say why", x.ID)
			}
			continue
		}
		if x.Shows == "" {
			t.Errorf("gap %q names a scenario but not the text its difference contains", x.ID)
		}
		if _, ok := all[x.Scenario]; !ok {
			t.Errorf("gap %q names the unknown scenario %q", x.ID, x.Scenario)
		}
	}
	r, err := LoadRules()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range r.RowFilters {
		if f.Gap != "" && !seen[f.Gap] {
			t.Errorf("a row filter names the unlisted gap %q", f.Gap)
		}
	}
	for _, tb := range r.Tables {
		if tb.Gap != "" && !seen[tb.Gap] {
			t.Errorf("a table rule names the unlisted gap %q", tb.Gap)
		}
	}
}

// TestTheComparisonSeesEveryKindOfDifference proves the comparison and the normalisation rules
// together cannot hide a change of ISK, a quantity, a time boundary, ownership, evidence or the
// count of rows: each is applied to one copy of the snapshot and must show up in the diff.
func TestTheComparisonSeesEveryKindOfDifference(t *testing.T) {
	rules, err := LoadRules()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "parity", "snapshot.sql"))
	if err != nil {
		t.Fatal(err)
	}
	const start = int64(1765000000000)
	dump := func(t *testing.T, tamper string) map[string]any {
		t.Helper()
		db := pgtest.Migrated(t)
		conn, err := pgx.Connect(context.Background(), db.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(context.Background(), string(snapshot)); err != nil {
			t.Fatal(err)
		}
		if tamper != "" {
			if _, err := conn.Exec(context.Background(), tamper); err != nil {
				t.Fatalf("tamper %q: %v", tamper, err)
			}
		}
		st, err := DumpState(context.Background(), conn, rules, start, start)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	same := func(a, b map[string]any) []string {
		return compare.Diff(compare.Result{Steps: []compare.StepResult{{Name: "s", State: a}}},
			compare.Result{Steps: []compare.StepResult{{Name: "s", State: b}}})
	}
	base := dump(t, "")
	if d := same(base, dump(t, "")); len(d) != 0 {
		t.Fatalf("two loads of one snapshot differ: %v", d)
	}
	tampers := map[string]string{
		"ISK":                "UPDATE contracts_obligations SET isk_in = isk_in + 1",
		"quantity":           "UPDATE contracts_items SET quantity = quantity + 1 WHERE line = 0",
		"time boundary":      "UPDATE contracts_obligations SET deadline_at = deadline_at + 1",
		"ownership":          "UPDATE contracts_obligations SET workspace_id = '00000000000000000000000000000002'",
		"evidence":           "DELETE FROM contracts_evidence WHERE kind = 'accepted'",
		"count of rows":      "INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind) VALUES ('b0000000000000000000000000000001', 2, 36, 1, 'give', 'stack')",
		"a sync state":       "UPDATE grants_sync_state SET next_eligible_at = next_eligible_at + 1",
		"a reservation":      "UPDATE inventory_reservations SET state = 'released'",
		"a goal line policy": "UPDATE planning_lines SET policy = 'wait' WHERE line_no = 1",
	}
	var names []string
	for n := range tampers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Run(n, func(t *testing.T) {
			if d := same(base, dump(t, tampers[n])); len(d) == 0 {
				t.Fatalf("a change of %s is not seen by the comparison", n)
			}
		})
	}
	t.Run("the order of a list in an answer", func(t *testing.T) {
		a := compare.Result{Steps: []compare.StepResult{{Name: "s", Body: []any{"a", "b"}}}}
		b := compare.Result{Steps: []compare.StepResult{{Name: "s", Body: []any{"b", "a"}}}}
		if len(compare.Diff(a, b)) == 0 {
			t.Fatal("a reordered list is not seen")
		}
	})
	t.Run("a different count of messages", func(t *testing.T) {
		a := compare.Result{Effects: []compare.Effect{{Kind: "discord", Detail: "x"}}}
		b := compare.Result{Effects: []compare.Effect{{Kind: "discord", Detail: "x"}, {Kind: "discord", Detail: "x"}}}
		if len(compare.Diff(a, b)) == 0 {
			t.Fatal("a repeated message is not seen")
		}
	})
}

// TestNoBehaviouralGapOrQuiescenceExclusionIsOpen is the closure of G06 parity (G06.7G): the list of
// tolerated gaps is empty, no row filter or table rule hides a gap, and the quiescence check
// ignores no queued work. A later change that tolerates a difference has to change this test too,
// on purpose and in review.
func TestNoBehaviouralGapOrQuiescenceExclusionIsOpen(t *testing.T) {
	g, err := LoadGaps()
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Gaps) != 0 {
		t.Errorf("known-gaps.json lists %d tolerated gaps; parity is closed", len(g.Gaps))
	}
	r, err := LoadRules()
	if err != nil {
		t.Fatal(err)
	}
	if r.QuiesceIgnore != "" {
		t.Errorf("quiesce_ignore %q hides queued work of one backend from the quiescence check", r.QuiesceIgnore)
	}
	for _, f := range r.RowFilters {
		if f.Gap != "" {
			t.Errorf("a row filter on %s hides the gap %q", f.Table, f.Gap)
		}
	}
	for _, tb := range r.Tables {
		if tb.Gap != "" {
			t.Errorf("a table rule on %s hides the gap %q", tb.Table, tb.Gap)
		}
	}
}

// TestGoRequiredAggregatesEveryJob fails when a job is added to the Go workflow and not to the
// aggregate `go-required`, the single check the main branch requires (G08). `publish` is the one
// job that must not be in it: it runs after go-required and only for tags.
func TestGoRequiredAggregatesEveryJob(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "go.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var jobs []string
	inJobs := false
	var needs string
	for _, l := range strings.Split(string(raw), "\n") {
		if l == "jobs:" {
			inJobs = true
			continue
		}
		if !inJobs {
			continue
		}
		if len(l) > 3 && l[:2] == "  " && l[2] != ' ' && l[2] != '#' && strings.HasSuffix(l, ":") {
			jobs = append(jobs, strings.TrimSuffix(strings.TrimSpace(l), ":"))
		}
		if strings.HasPrefix(l, "    needs: [") && len(jobs) > 0 && jobs[len(jobs)-1] == "go-required" {
			needs = l
		}
	}
	if needs == "" {
		t.Fatal("go-required has no `needs: [...]` line")
	}
	for _, j := range jobs {
		if j == "go-required" || j == "publish" {
			continue
		}
		if !strings.Contains(needs, j) {
			t.Errorf("go-required does not need %q: %s", j, needs)
		}
	}
	for _, want := range []string{"go", "web", "docs", "schema", "vulncheck", "compose-smoke"} {
		found := false
		for _, j := range jobs {
			found = found || j == want
		}
		if !found {
			t.Errorf("the Go workflow lost the %q job", want)
		}
	}
}
