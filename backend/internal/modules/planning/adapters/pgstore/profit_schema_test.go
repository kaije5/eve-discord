package pgstore_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// profitVersion is the L04 migration, found by version: planning owns 0030 to 0039.
const profitVersion = 38

// feeCharacterVersion adds the fee character column to the settings (amendment T11).
const feeCharacterVersion = 39

var profitTables = []string{"planning_profit_settings", "planning_profit_watch", "planning_profit_hidden",
	"planning_profit_dismissals", "planning_profit_seen"}

// Migration 0038 is numbered below 0050, which production already holds. The runner must still
// apply it, alone, and keep every other row of the history as it was.
func TestMigration0038AppliesOnADatabaseThatAlreadyHoldsMigration0050(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	all, err := migrate.LoadVerified(shippedMigrations)
	if err != nil {
		t.Fatal(err)
	}
	var without []migrate.Migration
	for _, m := range all {
		if m.Version != profitVersion && m.Version != feeCharacterVersion {
			without = append(without, m)
		}
	}
	if len(without) != len(all)-2 {
		t.Fatalf("migrations %d and %d do not ship", profitVersion, feeCharacterVersion)
	}
	db := pgtest.NewEmpty(t)
	if rep, err := migrate.Apply(ctx, secret.New(db.URL), without, nil); err != nil || rep.Applied[len(rep.Applied)-1] != last(without) {
		t.Fatalf("history before: %+v %v", rep, err)
	}
	conn := pgtest.Connect(t, db)
	for _, table := range profitTables {
		var present bool
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&present); err != nil || present {
			t.Fatalf("%s exists before 0038 (%v, %v)", table, present, err)
		}
	}
	rep, err := migrate.Apply(ctx, secret.New(db.URL), all, nil)
	if err != nil || !reflect.DeepEqual(rep.Applied, []int64{profitVersion, feeCharacterVersion}) {
		t.Fatalf("applied %+v, want %d then %d: %v", rep, profitVersion, feeCharacterVersion, err)
	}
	for _, table := range profitTables {
		var present bool
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&present); err != nil || !present {
			t.Fatalf("%s is missing after 0038 (%v, %v)", table, present, err)
		}
	}
	if err := migrate.Verify(ctx, secret.New(db.URL), all); err != nil {
		t.Fatalf("history is not whole: %v", err)
	}
}

// The database refuses what the rules forbid, whatever the code above it does.
func TestTheProfitTablesRefuseWhatTheRulesForbid(t *testing.T) {
	r := setup(t)
	const settings = `INSERT INTO planning_profit_settings (workspace_id, objective, price_basis, batch_runs, hub_station_ids, valuation_hub,
build_source_kind, build_source_character_id, build_location_id, facility_profile, min_margin_bp, exposure_cap_hundredths, version, updated_at) VALUES `
	ok := `('` + wsA + `', 'profit_per_hour', 'instant', 10, ARRAY[1,2], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`
	r.exec(settings + ok)
	refuse := map[string]string{
		"a second settings row":                settings + ok,
		"an unknown objective":                 settings + `('` + wsB + `', 'fun', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"an unknown basis":                     settings + `('` + wsB + `', 'margin', 'hope', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"zero runs":                            settings + `('` + wsB + `', 'margin', 'instant', 0, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"1001 runs":                            settings + `('` + wsB + `', 'margin', 'instant', 1001, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"four hubs":                            settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1,2,3,4], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"a valuation hub not a hub":            settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1,2], 3, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"a valuation hub with no hub":          settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[]::BIGINT[], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"hubs with no valuation hub":           settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], NULL, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"a build source with no place":         settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, 'manual', NULL, NULL, NULL, NULL, NULL, 1, 0)`,
		"a character source with no character": settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, 'character', NULL, 5, NULL, NULL, NULL, 1, 0)`,
		"a manual source with a character":     settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, 'manual', 7, 5, NULL, NULL, NULL, 1, 0)`,
		"a place with no source":               settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, 5, NULL, NULL, NULL, 1, 0)`,
		"an empty profile name":                settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, '', NULL, NULL, 1, 0)`,
		"a negative margin":                    settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, -1, NULL, 1, 0)`,
		"a negative exposure cap":              settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, -1, 1, 0)`,
		"version 0":                            settings + `('` + wsB + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 0, 0)`,
		"a settings row of no workspace":       settings + `('` + "dddddddddddddddddddddddddddddddd" + `', 'margin', 'instant', 10, ARRAY[1], 1, NULL, NULL, NULL, NULL, NULL, NULL, 1, 0)`,

		"an assumed ME of 11":          `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ('` + wsA + `', 1, 11, 0, 0)`,
		"an assumed TE of 21":          `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ('` + wsA + `', 1, 0, 21, 0)`,
		"an odd assumed TE":            `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ('` + wsA + `', 1, 0, 3, 0)`,
		"a negative product":           `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ('` + wsA + `', -1, 0, 0, 0)`,
		"a negative hidden blueprint":  `INSERT INTO planning_profit_hidden (workspace_id, blueprint_type_id, hidden_at) VALUES ('` + wsA + `', -1, 0)`,
		"an empty fingerprint":         `INSERT INTO planning_profit_dismissals (workspace_id, product_type_id, fingerprint, dismissed_at) VALUES ('` + wsA + `', 1, '', 0)`,
		"a fingerprint over 200 bytes": `INSERT INTO planning_profit_dismissals (workspace_id, product_type_id, fingerprint, dismissed_at) VALUES ('` + wsA + `', 1, repeat('x', 201), 0)`,
		"a seen row of no workspace":   `INSERT INTO planning_profit_seen (workspace_id, product_type_id, observed_at, seen_at) VALUES ('dddddddddddddddddddddddddddddddd', 1, 0, 0)`,
	}
	for name, sql := range refuse {
		t.Run(name, func(t *testing.T) {
			if _, err := r.conn.Exec(context.Background(), sql); err == nil {
				t.Fatal("the database accepted it")
			}
		})
	}
	r.exec(`INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ($1, 1, 10, 20, 0)`, wsA)
	if _, err := r.conn.Exec(context.Background(), `INSERT INTO planning_profit_watch (workspace_id, product_type_id, assumed_me, assumed_te, added_at) VALUES ($1, 1, 0, 0, 0)`, wsA); err == nil {
		t.Fatal("the database accepted a second watch row for one product")
	}
}

// Migration 0039 adds one nullable column to a table that 0038 made and that production may already
// hold rows of: it must apply alone on a history that ends at 0051, and keep the rows it finds.
func TestMigration0039AddsTheFeeCharacterToSettingsThatAlreadyExist(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	all, err := migrate.LoadVerified(shippedMigrations)
	if err != nil {
		t.Fatal(err)
	}
	var without []migrate.Migration
	for _, m := range all {
		if m.Version != feeCharacterVersion {
			without = append(without, m)
		}
	}
	if len(without) != len(all)-1 {
		t.Fatalf("migration %d does not ship", feeCharacterVersion)
	}
	db := pgtest.NewEmpty(t)
	if _, err := migrate.Apply(ctx, secret.New(db.URL), without, nil); err != nil {
		t.Fatal(err)
	}
	conn := pgtest.Connect(t, db)
	if _, err := conn.Exec(ctx, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, wsA); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO planning_profit_settings (workspace_id, objective, price_basis, batch_runs, hub_station_ids, valuation_hub, version, updated_at)
VALUES ($1, 'margin', 'listed', 25, ARRAY[60003760]::bigint[], 60003760, 3, 0)`, wsA); err != nil {
		t.Fatal(err)
	}
	rep, err := migrate.Apply(ctx, secret.New(db.URL), all, nil)
	if err != nil || !reflect.DeepEqual(rep.Applied, []int64{feeCharacterVersion}) {
		t.Fatalf("applied %+v, want only %d: %v", rep, feeCharacterVersion, err)
	}
	var fee *int64
	var runs int64
	if err := conn.QueryRow(ctx, `SELECT fee_character_id, batch_runs FROM planning_profit_settings WHERE workspace_id = $1`, wsA).Scan(&fee, &runs); err != nil || fee != nil || runs != 25 {
		t.Fatalf("the saved row after 0039: fee %v runs %d (%v)", fee, runs, err)
	}
	if _, err := conn.Exec(ctx, `UPDATE planning_profit_settings SET fee_character_id = 0 WHERE workspace_id = $1`, wsA); err == nil {
		t.Fatal("the database accepted character 0")
	}
	if err := migrate.Verify(ctx, secret.New(db.URL), all); err != nil {
		t.Fatalf("history is not whole: %v", err)
	}
}

// last is the highest version of a history: what the runner must report as applied last.
func last(ms []migrate.Migration) int64 {
	v := int64(0)
	for _, m := range ms {
		v = max(v, m.Version)
	}
	return v
}
