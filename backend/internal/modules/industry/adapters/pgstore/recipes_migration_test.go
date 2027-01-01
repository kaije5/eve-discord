package pgstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

const shippedMigrations = "../../../../../../migrations/postgres"

// Migration 0046 is numbered below 0050, which production already holds. The runner must still
// apply it: this proves it on a database whose history ends at 0050, rather than assuming it.
func TestMigration0046AppliesOnADatabaseThatAlreadyHoldsMigration0050(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	all, err := migrate.LoadVerified(shippedMigrations)
	if err != nil {
		t.Fatal(err)
	}
	var without []migrate.Migration
	for _, m := range all {
		if m.Version != 46 {
			without = append(without, m)
		}
	}
	db := pgtest.NewEmpty(t)
	if rep, err := migrate.Apply(ctx, secret.New(db.URL), without, nil); err != nil || rep.Applied[len(rep.Applied)-1] != without[len(without)-1].Version {
		t.Fatalf("history before: %+v %v", rep, err)
	}
	conn := pgtest.Connect(t, db)
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('industry_sde_recipes_product') IS NOT NULL`).Scan(&present); err != nil || present {
		t.Fatalf("the index exists before 0046 (%v, %v)", present, err)
	}

	rep, err := migrate.Apply(ctx, secret.New(db.URL), all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 1 || rep.Applied[0] != 46 {
		t.Fatalf("applied %v, want only [46]", rep.Applied)
	}
	var def string
	if err := conn.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'industry_sde_recipes_product'`).Scan(&def); err != nil {
		t.Fatalf("the index is missing after 0046: %v", err)
	}
	if want := "ON public.industry_sde_recipes USING btree (product_type_id, blueprint_type_id)"; !strings.Contains(def, want) {
		t.Fatalf("index definition %q does not contain %q", def, want)
	}
	if err := migrate.Verify(ctx, secret.New(db.URL), all); err != nil {
		t.Fatalf("history is not whole: %v", err)
	}
}
