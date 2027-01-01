package pgstore_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

const shippedMigrations = "../../../../../../migrations/postgres"

// firstTree and lastTree are the planning tree migrations, found by version: 0032 to 0037.
const (
	firstTree = 32
	lastTree  = 37
)

// The planning migrations 0032 to 0037 are numbered below 0050, which production already holds.
// The runner must still apply them: this proves it on a database whose history ends at 0050.
func TestMigrations0032To0037ApplyOnADatabaseThatAlreadyHoldsMigration0050(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	all, err := migrate.LoadVerified(shippedMigrations)
	if err != nil {
		t.Fatal(err)
	}
	var without []migrate.Migration
	for _, m := range all {
		if m.Version < firstTree || m.Version > lastTree {
			without = append(without, m)
		}
	}
	if len(all)-len(without) != lastTree-firstTree+1 {
		t.Fatalf("expected migrations %d to %d to ship, found %d of them", firstTree, lastTree, len(all)-len(without))
	}
	db := pgtest.NewEmpty(t)
	if rep, err := migrate.Apply(ctx, secret.New(db.URL), without, nil); err != nil || rep.Applied[len(rep.Applied)-1] != last(without) {
		t.Fatalf("history before: %+v %v", rep, err)
	}
	conn := pgtest.Connect(t, db)
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('planning_trees') IS NOT NULL`).Scan(&present); err != nil || present {
		t.Fatalf("planning_trees exists before 0032 (%v, %v)", present, err)
	}
	// An existing wait or buy line must survive the change to its policy check.
	if _, err := conn.Exec(ctx, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, wsA); err != nil {
		t.Fatal(err)
	}
	goalID := strings.Repeat("c", 32)
	if _, err := conn.Exec(ctx, `INSERT INTO planning_goals (goal_id, workspace_id, name, product_type_id, units, source_kind,
location_id, state, next_line_no, version, created_at, updated_at) VALUES ($1, $2, 'old', 1, 1, 'manual', 1, 'active', 3, 1, 0, 0)`, goalID, wsA); err != nil {
		t.Fatal(err)
	}
	for no, policy := range []string{"wait", "buy"} {
		if _, err := conn.Exec(ctx, `INSERT INTO planning_lines (goal_id, workspace_id, line_no, type_id, quantity, policy, revision, active)
VALUES ($1, $2, $3, $4, 5, $5, 1, 1)`, goalID, wsA, no+1, 100+no, policy); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := migrate.Apply(ctx, secret.New(db.URL), all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{32, 33, 34, 35, 36, 37}; !reflect.DeepEqual(rep.Applied, want) {
		t.Fatalf("applied %v, want only %v", rep.Applied, want)
	}
	for _, table := range []string{"planning_trees", "planning_tree_goals", "planning_tree_picks", "planning_tree_settings"} {
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&present); err != nil || !present {
			t.Fatalf("%s is missing after the migrations (%v, %v)", table, present, err)
		}
	}
	var wait, buy, withChild int
	if err := conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE policy = 'wait'), count(*) FILTER (WHERE policy = 'buy'),
count(*) FILTER (WHERE build_goal IS NOT NULL) FROM planning_lines WHERE goal_id = $1`, goalID).Scan(&wait, &buy, &withChild); err != nil || wait != 1 || buy != 1 || withChild != 0 {
		t.Fatalf("the existing lines changed: wait %d, buy %d, with a child %d (%v)", wait, buy, withChild, err)
	}
	if err := migrate.Verify(ctx, secret.New(db.URL), all); err != nil {
		t.Fatalf("history is not whole: %v", err)
	}
}

// treeRows inserts one tree of a workspace with a goal, a pick and the workspace's settings.
func (r *rig) treeRows(ws, goalID, tree string) {
	r.t.Helper()
	r.exec(`INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, location_id, state, version, created_at, updated_at)
VALUES ($1, $2, 1230, 2, 'manual', 60000004, 'active', 1, 0, 0)`, tree, ws)
	r.exec(`INSERT INTO planning_tree_goals (tree_id, goal_id, workspace_id, node_type_id, depth, position) VALUES ($1, $2, $3, 5000, 1, 1)`, tree, goalID, ws)
	r.exec(`INSERT INTO planning_tree_picks (tree_id, workspace_id, node_type_id, source_kind, location_id, free_units, created_at)
VALUES ($1, $2, 5000, 'manual', 60000009, 7, 0)`, tree, ws)
	r.exec(`INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, hauling_rate_hundredths, updated_at)
VALUES ($1, ARRAY[60003760, 60008494], 60003760, NULL, 0)`, ws)
}

var treeTables = []string{"planning_trees", "planning_tree_goals", "planning_tree_picks", "planning_tree_settings"}

func TestTheErasersAlsoRemoveTreeRowsOfTheWorkspaceAndOnlyThat(t *testing.T) {
	r := setup(t)
	a := must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part A", part)))
	b := must(r.svc.CreateGoal(ctx, r.b, childGoalSpec("Part B", part)))
	r.treeRows(wsA, a.ID, strings.Repeat("1", 32))
	r.treeRows(wsB, b.ID, strings.Repeat("2", 32))
	for _, tbl := range treeTables {
		if r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA) != 1 {
			t.Fatalf("%s has no row to erase: the test proves nothing", tbl)
		}
	}
	n, err := application.NewEraser(r.store).EraseWorkspace(ctx, r.a.Workspace())
	if err != nil || n != 1 {
		t.Fatalf("erased %d goals: %v", n, err)
	}
	for _, tbl := range treeTables {
		if left := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
		if kept := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsB); kept != 1 {
			t.Fatalf("%s: the other workspace has %d rows, want 1", tbl, kept)
		}
	}
}

func TestRemovingTheWorkspaceRowRemovesTreeRowsAndBuildLinesToo(t *testing.T) {
	r := setup(t)
	child := must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part", part)))
	must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	r.treeRows(wsA, child.ID, strings.Repeat("1", 32))
	other := must(r.svc.CreateGoal(ctx, r.b, childGoalSpec("Part B", part)))
	r.treeRows(wsB, other.ID, strings.Repeat("2", 32))
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for _, tbl := range append([]string{"planning_goals", "planning_lines"}, treeTables...) {
		if left := r.count("SELECT COUNT(*) FROM " + tbl + " WHERE workspace_id = '" + wsA + "'"); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
	}
	for _, tbl := range treeTables {
		if r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsB) != 1 {
			t.Fatalf("%s: the other workspace lost its row", tbl)
		}
	}
}

func TestErasingAWorkspaceWithBuildLinesRemovesParentAndChildTogether(t *testing.T) {
	r := setup(t)
	child := must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part", part)))
	must(r.svc.CreateGoal(ctx, r.a, parentOf(child.ID, 4)))
	n, err := application.NewEraser(r.store).EraseWorkspace(ctx, r.a.Workspace())
	if err != nil || n != 2 {
		t.Fatalf("erased %d goals: %v", n, err)
	}
	if r.count(`SELECT COUNT(*) FROM planning_lines WHERE workspace_id = $1`, wsA) != 0 {
		t.Fatal("lines are left")
	}
}

func TestTheTreeTablesRefuseWhatTheRulesForbid(t *testing.T) {
	r := setup(t)
	g1 := must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part", part)))
	g2 := must(r.svc.CreateGoal(ctx, r.a, childGoalSpec("Part 2", part+1)))
	tree := strings.Repeat("1", 32)
	r.treeRows(wsA, g1.ID, tree)
	other := strings.Repeat("3", 32)
	newTree := func(units, state, workspace string) string {
		return `INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, location_id, state, version, created_at, updated_at)
VALUES ('` + other + `', '` + workspace + `', 1, ` + units + `, 'manual', 1, '` + state + `', 1, 0, 0)`
	}
	treeGoal := func(goal, node, depth, position string) string {
		return `INSERT INTO planning_tree_goals (tree_id, goal_id, workspace_id, node_type_id, depth, position)
VALUES ('` + tree + `', '` + goal + `', '` + wsA + `', ` + node + `, ` + depth + `, ` + position + `)`
	}
	settings := func(hubs, valuation string) string {
		return `INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, updated_at)
VALUES ('` + wsB + `', ` + hubs + `, ` + valuation + `, 0)`
	}
	refused := map[string]string{
		"a goal in two places":             treeGoal(g1.ID, "9", "1", "2"),
		"a node built twice in one tree":   treeGoal(g2.ID, "5000", "1", "2"),
		"two goals in one place":           treeGoal(g2.ID, "5001", "1", "1"),
		"a tree deeper than 8":             treeGoal(g2.ID, "5001", "9", "2"),
		"zero units":                       newTree("0", "active", wsA),
		"an unknown tree state":            newTree("1", "done", wsA),
		"a tree of no workspace":           newTree("1", "active", strings.Repeat("d", 32)),
		"a second pick for one node":       `INSERT INTO planning_tree_picks (tree_id, workspace_id, node_type_id, source_kind, location_id, free_units, created_at) VALUES ('` + tree + `', '` + wsA + `', 5000, 'manual', 1, 1, 0)`,
		"a pick with negative free units":  `INSERT INTO planning_tree_picks (tree_id, workspace_id, node_type_id, source_kind, location_id, free_units, created_at) VALUES ('` + tree + `', '` + wsA + `', 5001, 'manual', 1, -1, 0)`,
		"nine hubs":                        settings("ARRAY[1,2,3,4,5,6,7,8,9]", "1"),
		"no hub":                           settings("ARRAY[]::BIGINT[]", "1"),
		"a valuation hub outside the hubs": settings("ARRAY[1,2]", "3"),
		"a negative hauling rate": `INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, hauling_rate_hundredths, updated_at)
VALUES ('` + wsB + `', ARRAY[1], 1, -1, 0)`,
	}
	for name, sql := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := r.conn.Exec(ctx, sql); err == nil {
				t.Fatal("the database accepted it")
			}
		})
	}
	// Removing a tree removes its goals' places and picks but not the goals.
	r.exec(`DELETE FROM planning_trees WHERE tree_id = $1`, tree)
	if r.count(`SELECT COUNT(*) FROM planning_tree_goals`)+r.count(`SELECT COUNT(*) FROM planning_tree_picks`) != 0 {
		t.Fatal("tree goals or picks survived their tree")
	}
	if r.count(`SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, wsA) != 2 {
		t.Fatal("removing a tree removed a goal")
	}
}

// Migration 0036 adds a column to a table that production may already hold rows of. It must apply
// after 0050 with a settings row in place, keep that row, and leave the profile unset.
func TestMigration0036AppliesOnADatabaseThatHoldsMigration0050AndASettingsRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	all, err := migrate.LoadVerified(shippedMigrations)
	if err != nil {
		t.Fatal(err)
	}
	var before []migrate.Migration
	for _, m := range all {
		if m.Version != 36 {
			before = append(before, m)
		}
	}
	if len(before) != len(all)-1 {
		t.Fatal("migration 36 does not ship")
	}
	db := pgtest.NewEmpty(t)
	if rep, err := migrate.Apply(ctx, secret.New(db.URL), before, nil); err != nil || rep.Applied[len(rep.Applied)-1] != last(before) {
		t.Fatalf("history before: %+v %v", rep, err)
	}
	conn := pgtest.Connect(t, db)
	if _, err := conn.Exec(ctx, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, wsA); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, updated_at)
VALUES ($1, ARRAY[60003760], 60003760, 0)`, wsA); err != nil {
		t.Fatal(err)
	}
	rep, err := migrate.Apply(ctx, secret.New(db.URL), all, nil)
	if err != nil || !reflect.DeepEqual(rep.Applied, []int64{36}) {
		t.Fatalf("applied %+v, want only 36: %v", rep, err)
	}
	var hubs int
	var profile *string
	if err := conn.QueryRow(ctx, `SELECT cardinality(hub_station_ids), facility_profile FROM planning_tree_settings WHERE workspace_id = $1`, wsA).Scan(&hubs, &profile); err != nil || hubs != 1 || profile != nil {
		t.Fatalf("the existing row changed: %d hubs, profile %v (%v)", hubs, profile, err)
	}
	for name, bad := range map[string]string{"an empty name": "''", "a name over 80 characters": "'" + strings.Repeat("x", 81) + "'"} {
		if _, err := conn.Exec(ctx, `UPDATE planning_tree_settings SET facility_profile = `+bad); err == nil {
			t.Fatalf("the database accepted %s", name)
		}
	}
	if _, err := conn.Exec(ctx, `UPDATE planning_tree_settings SET facility_profile = 'Home'`); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Verify(ctx, secret.New(db.URL), all); err != nil {
		t.Fatalf("history is not whole: %v", err)
	}
}

// Found by the L03 acceptance run: erasing a workspace with a built tree failed for some goal ids,
// and with it the deletion of the account. The foreign key from a build line to its child goal was
// checked at the end of the statement, before the lines of a goal that goes in the same statement
// had gone with it. Which goal the database removes first follows the ids, so the order must not
// matter; random ids cover the orders.
func TestErasingAWorkspaceWorksWhateverOrderTheParentAndChildGoalsAreRemovedIn(t *testing.T) {
	r := setupTrees(t)
	trees := r.newTrees(func(d *application.TreeDeps) { d.IDs = id.Random{} })
	for i := 0; i < 24; i++ {
		if _, err := trees.Create(ctx, r.a, spec(true)); err != nil {
			t.Fatal(err)
		}
		if r.count(`SELECT COUNT(*) FROM planning_lines WHERE workspace_id = $1 AND policy = 'build'`, wsA) == 0 {
			t.Fatal("the tree has no build line: the test proves nothing")
		}
		if _, err := application.NewEraser(r.store).EraseWorkspace(ctx, r.a.Workspace()); err != nil {
			t.Fatalf("erasing round %d: %v", i, err)
		}
		for _, tbl := range []string{"planning_goals", "planning_lines", "planning_trees"} {
			if left := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA); left != 0 {
				t.Fatalf("round %d: %s has %d rows left", i, tbl, left)
			}
		}
	}
}

// The same holds when the whole workspace row goes and the database cascades.
func TestRemovingTheWorkspaceRowWorksWhateverOrderTheParentAndChildGoalsAreRemovedIn(t *testing.T) {
	r := setupTrees(t)
	trees := r.newTrees(func(d *application.TreeDeps) { d.IDs = id.Random{} })
	for i := 0; i < 24; i++ {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0) ON CONFLICT DO NOTHING`, wsA)
		if _, err := trees.Create(ctx, r.a, spec(true)); err != nil {
			t.Fatal(err)
		}
		r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
		if left := r.count(`SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, wsA); left != 0 {
			t.Fatalf("round %d: %d goals left", i, left)
		}
	}
}
