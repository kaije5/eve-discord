package app_test

// The grants maintenance (G06.7B) is part of every start, whatever the grants switch says: owed
// purges are finished at start and a schedule keeps retrying them, and an installation with nothing
// to look after gets no schedule, as in the reference.

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

func scheduleCount(t *testing.T, e env) int {
	t.Helper()
	var n int
	if err := pgtest.Connect(t, e.db).QueryRow(context.Background(), `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'grants-rotate-keys' AND job_type = 'grants.rotate_keys' AND interval_ms = 3600000 AND enabled = 1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestWithGrantsOnTheMaintenanceIsScheduledHourly(t *testing.T) {
	e := setup(t)
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = start(t, e, e.config(t, "GRANTS__ENABLED", "true", "WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist))
	if n := scheduleCount(t, e); n != 1 {
		t.Fatalf("%d maintenance schedules, want 1", n)
	}
}

func TestWithGrantsOffNothingOwedMeansNoScheduleAndAnOwedPurgeIsFinishedAndKeepsItOn(t *testing.T) {
	e := setup(t)
	_, cancel := start(t, e, e.config(t, "GRANTS__ENABLED", "false"))
	if n := scheduleCount(t, e); n != 0 {
		t.Fatalf("%d maintenance schedules on an empty installation, want 0", n)
	}
	cancel()

	// A removal under an earlier configuration left a purge owed (synthetic row).
	db := pgtest.Connect(t, e.db)
	if _, err := db.Exec(context.Background(), `INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) VALUES ('0123456789abcdef0123456789abcdef', 2112000001, 'inventory,wallet', 1)`); err != nil {
		t.Fatal(err)
	}
	_, _ = start(t, e, e.config(t, "GRANTS__ENABLED", "false"))
	var owed int
	if err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM grants_pending_purges`).Scan(&owed); err != nil {
		t.Fatal(err)
	}
	if owed != 0 {
		t.Fatalf("the owed purge was not finished at start with grants off: %d rows", owed)
	}
	if n := scheduleCount(t, e); n != 1 {
		t.Fatalf("%d maintenance schedules with a purge owed at start, want 1", n)
	}
}
