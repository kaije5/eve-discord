package app_test

// The G05 exit: all twelve L02 modules are wired in one process, and deleting one account clears
// the workspace's rows in every one of them while the other workspace keeps every row it had. The
// list of tables is not written down here: it is read from the database, so a module that adds a
// workspace table without seeding it here fails this test instead of escaping it.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	alertsdomain "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// transient tables hold work a deletion starts and a worker finishes; they are checked after the
// workers had their turn, and are not seeded.
var transientWorkspaceTables = map[string]string{
	"accounts_pending_removals":  "owed by a deletion, settled by the removal job",
	"grants_pending_purges":      "owed by a disconnect, settled by the purge job",
	"logistics_pending_releases": "owed by a cancelled trip, settled by the release job",
}

func (w *todayWorld) workspaceTables(t *testing.T) []string {
	t.Helper()
	rows, err := w.conn.Query(context.Background(), `SELECT table_name FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name = 'workspace_id' ORDER BY table_name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func (w *todayWorld) countsOf(t *testing.T, tables []string, ws string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tbl := range tables {
		out[tbl] = w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", ws)
	}
	return out
}

// seedEveryModule gives the user rows in every module that owns workspace data. Real services and
// routes make what they can; the rest are the rows a sync or a job would have written.
func (w *todayWorld) seedEveryModule(t *testing.T, u user, n int, discord string) {
	t.Helper()
	ctx, act, ws := context.Background(), w.act(t, u), u.workspace
	ch := int64(u.pilot.Character)
	now := int64(w.now())

	// accounts, grants, inventory: a consented character with stock, plus the pilot's own entries.
	w.esi.set(u.pilot.Character, assetsOfA())
	w.grantAssets(t, u)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, u).Snapshots) == 1 })
	if status, raw := w.send(t, "PUT", fmt.Sprintf("/api/v1/stock/floors/%d", planBought), `{"quantity":5}`, u); status != 200 && status != 204 {
		t.Fatalf("floor: %d %s", status, raw)
	}
	if status, raw := w.send(t, "PUT", "/api/v1/stock/aliases/60003760", `{"alias":"Home"}`, u); status != 204 {
		t.Fatalf("alias: %d %s", status, raw)
	}

	// colonies: the layout and its pins by the sync, a pickup and a reminder.
	w.colony(t, u, w.now()+hours(3))
	w.sql(t, `INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id, type_id, proposed_amount, proposed_basis, state, proposed_at)
		VALUES ($1, $2, $3, $4, $5, 100, 'observed', 'proposed', 1)`, fmt.Sprintf("%032x", 5000+n), ws, ch, planPlanet, planPI)
	w.sql(t, `INSERT INTO colonies_reminders (reminder_id, workspace_id, character_id, planet_id, pin_id, expiry_at, lead_secs, state, created_at)
		VALUES ($1, $2, $3, $4, 1, $5, 3600, 'pending', 1)`, fmt.Sprintf("%032x", 5100+n), ws, ch, planPlanet, now+int64(hours(3)))

	// contracts: an obligation by the route, a reminder and a source row.
	if status, raw := w.send(t, "POST", "/api/v1/obligations/manual",
		fmt.Sprintf(`{"kind":"item_exchange","title":"By hand","start_location_id":"%d","items":[{"type_id":%d,"quantity":5,"give":true}]}`, planHome, planBought), u); status != 200 && status != 201 {
		t.Fatalf("manual obligation: %d %s", status, raw)
	}
	w.sql(t, `INSERT INTO contracts_reminders (reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state, created_at)
		SELECT $2, workspace_id, obligation_id, 4102444800000, 86400, 'pending', 1 FROM contracts_obligations WHERE workspace_id = $1 LIMIT 1`, ws, fmt.Sprintf("%032x", 5200+n))
	w.sql(t, `INSERT INTO contracts_sources (workspace_id, character_id, committed_at) VALUES ($1, $2, 1)`, ws, ch)

	// finance: a lot and a transfer by the routes, a sale, a journal row and a source row.
	if status, raw := w.send(t, "POST", "/api/v1/finance/lots", `{"type_id":35,"quantity":7,"unit_cost":"3.50"}`, u); status != 200 {
		t.Fatalf("lot: %d %s", status, raw)
	}
	if status, raw := w.send(t, "POST", "/api/v1/finance/transfers",
		fmt.Sprintf(`{"kind":"isk","from_character":"%d","to_character":"%d","amount":"5.00"}`, ch, ch+100), u); status != 200 {
		t.Fatalf("transfer: %d %s", status, raw)
	}
	w.sql(t, `INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price, sold_at, version, author, created_at, updated_at)
		VALUES ($1, $2, 'manual', 35, 1, 400, 1, 1, 'test', 1, 1)`, fmt.Sprintf("%032x", 5300+n), ws)
	w.sql(t, `INSERT INTO finance_journal (workspace_id, character_id, journal_id, ref_type, amount, entry_at, first_seen_at)
		VALUES ($1, $2, 1, 'market_transaction', 100, 1, 1)`, ws, ch)
	w.sql(t, `INSERT INTO finance_sources (workspace_id, character_id, committed_at) VALUES ($1, $2, 1)`, ws, ch)

	// planning: a goal with a committed shopping line and a receipt and an export, as the earlier
	// steps would leave them; logistics: a trip with a return line that was collected.
	g := w.goal(t, u, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, u, g.ID)
	shop := openOf(t, g, planapp.Shopping)
	if _, err := w.r.Planning().Commit(ctx, act, shop.ID); err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO planning_receipts (workspace_id, goal_id, line_no, source_kind, source_id, quantity, created_at) VALUES ($1, $2, 2, 'trip', $3, 5, 1)`,
		ws, g.ID, "line-"+ws[:8])
	w.sql(t, `INSERT INTO planning_exports (goal_id, workspace_id, idempotency_key, quantity, created_at) VALUES ($1, $2, 'k', 1, 1)`, g.ID, ws)
	// The build planner's tree rows (L03 T5): a tree with a goal, a stock pick and the settings.
	tree := fmt.Sprintf("%032x", 5400+n)
	w.sql(t, `INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, location_id, state, version, created_at, updated_at)
		VALUES ($1, $2, 1230, 2, 'manual', 60000004, 'active', 1, 1, 1)`, tree, ws)
	w.sql(t, `INSERT INTO planning_tree_goals (tree_id, goal_id, workspace_id, node_type_id, depth, position) VALUES ($1, $2, $3, 1230, 0, 1)`, tree, g.ID, ws)
	w.sql(t, `INSERT INTO planning_tree_picks (tree_id, workspace_id, node_type_id, source_kind, location_id, free_units, created_at)
		VALUES ($1, $2, 1230, 'manual', 60000009, 7, 1)`, tree, ws)
	w.sql(t, `INSERT INTO planning_tree_settings (workspace_id, hub_station_ids, valuation_hub, updated_at) VALUES ($1, ARRAY[60003760], 60003760, 1)`, ws)
	// The profit finder's rows (L04 T6): settings, a watchlist item, a hidden blueprint, a dismissal and a seen row.
	w.sql(t, `INSERT INTO planning_profit_settings (workspace_id, objective, price_basis, batch_runs, hub_station_ids, valuation_hub, version, updated_at)
		VALUES ($1, 'profit_per_hour', 'instant', 10, ARRAY[60003760], 60003760, 1, 1)`, ws)
	w.sql(t, `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ($1, 1230, 0, 0, 1)`, ws)
	w.sql(t, `INSERT INTO planning_profit_hidden (workspace_id, blueprint_type_id, hidden_at) VALUES ($1, 1231, 1)`, ws)
	w.sql(t, `INSERT INTO planning_profit_dismissals (workspace_id, product_type_id, fingerprint, figure, dismissed_at) VALUES ($1, 1232, 'f', -100, 1)`, ws)
	w.sql(t, `INSERT INTO planning_profit_seen (workspace_id, product_type_id, profit, observed_at, seen_at) VALUES ($1, 1233, 100, 1, 1)`, ws)
	tv := w.trip(t, u)
	tv = w.returnLine(t, u, tv, planBought, 50, shop.RequirementRef)
	if _, err := w.r.Logistics().Collect(ctx, act, tripLineOf(t, tv, planBought).ID, 0, 20, logapp.Web); err != nil {
		t.Fatal(err)
	}

	w.stockOf(t, u, planBought, 1000)
	// industry: a blueprint and a plan holding real stock by the service, the character
	// observations and a profile by the rows a sync and a pilot would have written.
	bp, err := w.r.Industry().AddBlueprint(ctx, w.ws(t, u), industry.NewBlueprint{BlueprintType: 1000, ProductType: planProduct, ProductPerRun: 2,
		Kind: industry.Original, RecipeVersion: "v1", Materials: []industry.Material{{Type: planBought, Base: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := w.r.Industry().CreatePlan(ctx, w.ws(t, u), industry.NewPlan{BlueprintID: bp.ID, Name: "Hull run", Runs: 2,
		Source: inventory.ManualSource(), LocationID: planHome})
	if err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO industry_character_blueprints (workspace_id, character_id, item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level)
		VALUES ($1, $2, 1, 1000, $3, 'Hangar', 1, -1, 0, 0)`, ws, ch, planHome)
	w.sql(t, `INSERT INTO industry_character_jobs (workspace_id, character_id, job_id, activity_id, blueprint_item_id, blueprint_type_id, product_type_id, runs, facility_id, status, starts_at, ends_at)
		VALUES ($1, $2, 1, 1, 1, 1000, $3, 1, $4, 'active', 1, 2)`, ws, ch, planProduct, planHome)
	w.sql(t, `INSERT INTO industry_character_skills (workspace_id, character_id, skill_id, level) VALUES ($1, $2, 3380, 5)`, ws, ch)
	w.sql(t, `INSERT INTO industry_character_standings (workspace_id, character_id, from_id, from_type, standing_milli) VALUES ($1, $2, 1, 'npc_corp', 1000)`, ws, ch)
	w.sql(t, `INSERT INTO industry_observation_state (workspace_id, character_id, source, synced_at, row_count) VALUES ($1, $2, 'jobs', 1, 1)`, ws, ch)
	w.sql(t, `INSERT INTO industry_job_claims (workspace_id, character_id, job_id, plan_id) VALUES ($1, $2, 1, $3)`, ws, ch, plan.ID)
	w.sql(t, `INSERT INTO industry_facility_profiles (workspace_id, name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp, material_modifiers_bp, time_modifiers_bp, is_npc_station)
		VALUES ($1, 'Home', 30000142, 0, 0, 0, '[]', '[]', true)`, ws)

	// today: a snooze of the extractor item.
	if status, _ := w.send(t, "PUT", snoozePath(func() string { i, _ := w.today(t, u).find("colonies:extractor:"); return i.Key }()), "", u); status != 200 {
		t.Fatalf("snooze: %d", status)
	}

	// market alerts: the Discord user is linked to the account and owns an alert.
	w.discordLink(t, discord, u.pilot)
	th, err := alertsdomain.AbsoluteThreshold(mustPrice(t, 10_000), alertsdomain.Above)
	if err != nil {
		t.Fatal(err)
	}
	var owner id.DiscordUser
	if _, err := fmt.Sscan(discord, &owner); err != nil {
		owner = id.NewDiscordUser(uint64(n) + 3300)
	}
	owner = id.NewDiscordUser(uint64(3300 + n))
	if _, err := w.r.Alerts().Create(ctx, owner, alertsapp.Spec{Market: market.Market{Region: 10000002, Type: planBought}, Scope: market.Region(),
		Side: market.Sell, Threshold: th, Repeat: true}); err != nil {
		t.Fatalf("alert: %v", err)
	}
}

func mustPrice(t *testing.T, hundredths int64) money.Price {
	t.Helper()
	p, err := money.NewPrice(hundredths)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDeletingOneAccountClearsEveryModuleAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newWallClockTodayWorld(t, "FINANCE__ENABLED", "true")
	a := w.signIn(t, pilot(90000401, "Alpha"))
	b := w.signIn(t, pilot(90000402, "Bravo"))
	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge')`)
	w.seedEveryModule(t, a, 1, "3301")
	w.seedEveryModule(t, b, 2, "3302")

	tables := w.workspaceTables(t)
	if len(tables) < 40 {
		t.Fatalf("only %d tables carry a workspace: the schema read is wrong: %v", len(tables), tables)
	}
	beforeA, beforeB := w.countsOf(t, tables, a.workspace), w.countsOf(t, tables, b.workspace)
	var unseeded []string
	for _, tbl := range tables {
		if _, transient := transientWorkspaceTables[tbl]; transient {
			continue
		}
		if beforeA[tbl] == 0 || beforeB[tbl] == 0 {
			unseeded = append(unseeded, fmt.Sprintf("%s (A %d, B %d)", tbl, beforeA[tbl], beforeB[tbl]))
		}
	}
	if len(unseeded) > 0 {
		t.Fatalf("the exit test proves nothing for %d table(s) it did not fill, so it refuses to pass:\n  %s", len(unseeded), strings.Join(unseeded, "\n  "))
	}
	alertsOf := func(n int) int {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = $1`, 3300+n)
	}
	if alertsOf(1) != 1 || alertsOf(2) != 1 {
		t.Fatalf("alerts before: A %d, B %d", alertsOf(1), alertsOf(2))
	}

	yes, _ := w.ask(t, "3301", "eve-delete-account")
	if text := w.press(t, "3301", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	// The removal, purge and release jobs finish what the deletion started.
	deadline := time.Now().Add(30 * time.Second)
	for {
		left := 0
		for tbl := range transientWorkspaceTables {
			left += w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", a.workspace)
		}
		if left == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	afterA, afterB := w.countsOf(t, tables, a.workspace), w.countsOf(t, tables, b.workspace)
	var dirty, changed []string
	for _, tbl := range tables {
		if afterA[tbl] != 0 {
			dirty = append(dirty, fmt.Sprintf("%s: %d", tbl, afterA[tbl]))
		}
		if afterB[tbl] != beforeB[tbl] {
			changed = append(changed, fmt.Sprintf("%s: %d -> %d", tbl, beforeB[tbl], afterB[tbl]))
		}
	}
	sort.Strings(dirty)
	if len(dirty) > 0 {
		t.Errorf("the deleted workspace still has rows in %d table(s):\n  %s", len(dirty), strings.Join(dirty, "\n  "))
	}
	if len(changed) > 0 {
		t.Errorf("the other workspace changed in %d table(s):\n  %s", len(changed), strings.Join(changed, "\n  "))
	}
	if alertsOf(1) != 0 || alertsOf(2) != 1 {
		t.Errorf("alerts after: A %d (want 0), B %d (want 1)", alertsOf(1), alertsOf(2))
	}
	// Tables without a workspace column hang off a parent; none may hold a row without one.
	for _, q := range []struct{ child, parent, key string }{
		{"contracts_items", "contracts_obligations", "obligation_id"},
		{"contracts_evidence", "contracts_obligations", "obligation_id"},
		{"contracts_reviews", "contracts_obligations", "obligation_id"},
		{"grants_features", "grants_grants", "grant_id"},
		{"grants_sync_state", "grants_grants", "grant_id"},
		{"inventory_groups", "inventory_snapshots", "snapshot_id"},
	} {
		if n := w.count(t, fmt.Sprintf(`SELECT COUNT(*) FROM %s c WHERE NOT EXISTS (SELECT 1 FROM %s p WHERE p.%s = c.%s)`, q.child, q.parent, q.key, q.key)); n != 0 {
			t.Errorf("%d orphan rows in %s", n, q.child)
		}
	}
	// The survivor still works through the real routes.
	if v := w.today(t, b); len(v.Snoozed) != 1 {
		t.Errorf("B's Today after A's deletion: %+v", v)
	}
}
