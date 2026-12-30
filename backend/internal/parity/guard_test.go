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
		if !covered[route] {
			missing = append(missing, route)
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
	if !seen["G01-alert-dm-actions"] {
		t.Error("the code tolerates G01-alert-dm-actions but the list does not have it")
	}
}

// TestKnownGapsStillDiffer runs each gap's scenario with the gaps not tolerated and requires the
// difference the gap describes. A gap whose difference is gone is closed and must leave the list.
func TestKnownGapsStillDiffer(t *testing.T) {
	if os.Getenv("PARITY_RUST_SERVER") == "" {
		if os.Getenv("PARITY_REQUIRED") != "" {
			t.Fatal("PARITY_REQUIRED is set but PARITY_RUST_SERVER is not")
		}
		t.Skip("PARITY_RUST_SERVER is not set (scripts/parity-rust.sh builds it)")
	}
	g, err := LoadGaps()
	if err != nil {
		t.Fatal(err)
	}
	all := scenarios(t)
	t.Setenv("PARITY_STRICT_GAPS", "1")
	for _, x := range g.Gaps {
		if x.Scenario == "" {
			continue
		}
		t.Run(x.ID, func(t *testing.T) {
			sc := all[x.Scenario]
			d := compare.Diff(run(t, Rust, sc), run(t, Go, sc))
			if !strings.Contains(strings.Join(d, "\n"), x.Shows) {
				t.Fatalf("gap %s no longer differs (looked for %q): remove it from known-gaps.json", x.ID, x.Shows)
			}
		})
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
