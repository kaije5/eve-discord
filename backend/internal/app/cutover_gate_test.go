package app_test

import (
	"context"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// With DATABASE__REQUIRE_CUTOVER on, no Go worker starts, and nothing is migrated, before the
// cutover tool has written its completion marker for this process's Redis namespace.
func TestStartRefusesADatabaseWhoseCutoverHasNotCompleted(t *testing.T) {
	e := setup(t)
	_, err := app.Start(context.Background(), e.config(t, "DATABASE__REQUIRE_CUTOVER", "true"), e.logger())
	if err == nil || !strings.Contains(err.Error(), "cutover") {
		t.Fatalf("err = %v, want a refusal that names the cutover", err)
	}
	if n := appliedMigrations(t, e); n != 0 {
		t.Fatalf("a refused start applied %d migrations", n)
	}
}

func TestStartRunsOnlyAfterTheCutoverMarkerNamesItsNamespace(t *testing.T) {
	e := setup(t)
	cfg := e.config(t)
	if _, err := app.Migrate(context.Background(), cfg, e.logger()); err != nil {
		t.Fatal(err)
	}
	ms, err := migrate.LoadVerified("../../../migrations/postgres")
	if err != nil {
		t.Fatal(err)
	}
	opts := cutover.Options{
		DatabaseURL: secret.New(e.db.URL), ExpectDatabase: e.db.Name, Migrations: ms, Redis: e.ns.Client,
		LegacyNamespace: e.ns.Prefix + "-rust", NewNamespace: e.ns.Prefix, Apply: true, AcceptUncertain: true,
		Clock: clock.System{},
	}
	if _, err := cutover.Run(context.Background(), opts); err != nil {
		t.Fatalf("cutover: %v", err)
	}
	// A process configured with another namespace is refused: the reset prepared this one.
	_, err = app.Start(context.Background(), e.config(t, "DATABASE__REQUIRE_CUTOVER", "true", "REDIS__KEY_NAMESPACE", e.ns.Prefix+"other"), e.logger())
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("err = %v, want a namespace refusal", err)
	}
	r, _ := start(t, e, e.config(t, "DATABASE__REQUIRE_CUTOVER", "true"))
	if code, _ := get(t, r, "/readyz"); code != 200 {
		t.Fatalf("readyz %d", code)
	}
}
