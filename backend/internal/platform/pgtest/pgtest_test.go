package pgtest_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

// Tests run in parallel packages on one server: each gets a database of its own, migrated with the
// real history, with foreign keys in force.
func TestEveryTestDatabaseIsPrivateAndCarriesTheRealSchema(t *testing.T) {
	a, b := pgtest.Migrated(t), pgtest.Migrated(t)
	if a.Name == b.Name {
		t.Fatal("two tests share a database")
	}
	ca, cb := pgtest.Connect(t, a), pgtest.Connect(t, b)
	ctx := context.Background()
	if _, err := ca.Exec(ctx, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ('0123456789abcdef0123456789abcdef', 'personal', 0)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := cb.QueryRow(ctx, `SELECT count(*) FROM accounts_workspaces`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the other database sees %d rows (%v)", n, err)
	}
	// A child row without its parent is refused: foreign keys are always enforced.
	if _, err := cb.Exec(ctx, `INSERT INTO accounts_users (discord_user_id, workspace_id, created_at) VALUES (1, 'ffffffffffffffffffffffffffffffff', 0)`); err == nil {
		t.Fatal("a foreign key was not enforced")
	}
}
