package app_test

// L04 T7: the profit finder's use cases wired over the real store, market data and industry. The
// owned blueprints, skills and prices of the acceptance scenario are T10's; this test proves the
// composition: the settings are checked against the real catalog and stored, the markets are held
// and released through the real demand holders, and a repair at start is harmless.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func TestTheProfitFinderIsWiredOverTheRealModules(t *testing.T) {
	w := newHubWorld(t)
	w.stopApp(t)
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.cfg = w.e.config(t, "WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"COLONIES__ENABLED", "true", "INDUSTRY__ENABLED", "true", "LOGISTICS__ENABLED", "true", "CONTRACTS__ENABLED", "true", "PLANNING__ENABLED", "true")
	w.startApp(t)
	ctx := context.Background()
	profit := w.r.PlanningProfit()
	if profit == nil {
		t.Fatal("planning is on, so the finder is wired")
	}
	const workspace = "0123456789abcdef0123456789abcdef"
	w.sql(t, `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, workspace)
	a := actors.For(t, workspace)

	l, err := profit.List(ctx, a, application.ProfitView{})
	if err != nil || l.Configured || len(l.Ranked)+len(l.Unranked) != 0 {
		t.Fatalf("a new workspace has no hub: %+v %v", l, err)
	}
	s := application.DefaultProfitSettings()
	s.Hubs, s.ValuationHub = []uint64{60000001}, 60000001
	if _, err := profit.SaveSettings(ctx, a, s, 0); err == nil {
		t.Fatal("a hub the catalog does not know is refused")
	}
	s.Hubs, s.ValuationHub = []uint64{jita}, jita
	v, err := profit.SaveSettings(ctx, a, s, 0)
	if err != nil || v != 1 {
		t.Fatalf("save: %d %v", v, err)
	}
	if _, err := profit.SaveSettings(ctx, a, s, 0); err == nil {
		t.Fatal("a stale version is a conflict")
	}
	l, err = profit.List(ctx, a, application.ProfitView{})
	if err != nil || !l.Configured || len(l.Ranked)+len(l.Unranked) != 0 || l.Formula == 0 {
		t.Fatalf("a hub and no blueprint: %+v %v", l, err)
	}
	if n := w.holds(t, "planning:profit:"+workspace); n != 0 {
		t.Fatalf("no candidate, no market held: %d", n)
	}
	if n, err := profit.RestoreHolds(ctx); err != nil || n != 1 {
		t.Fatalf("restore at start: %d %v", n, err)
	}
}
