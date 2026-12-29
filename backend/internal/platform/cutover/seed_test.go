package cutover_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

// Everything here is synthetic: identifiers are counters, names are placeholders. Nothing is read
// from a real deployment.

const (
	ws1 = "00000000000000000000000000000001"
	ws2 = "00000000000000000000000000000002"
)

// exec runs statements on a short-lived connection, so no session of the test stays open while
// the tool checks for other writers.
func exec(t *testing.T, db pgtest.Database, sql string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	if _, err := c.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

func scalar[T any](t *testing.T, db pgtest.Database, sql string, args ...any) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	var v T
	if err := c.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return v
}

// seedClock is the millisecond the synthetic Rust-era rows were written at.
const seedClock int64 = 1_800_000_000_000

// seedSynthetic fills a migrated database with a small, invented L02-shaped population that
// covers every kind of pending effect the tool classifies.
func seedSynthetic(t *testing.T, db pgtest.Database) {
	t.Helper()
	exec(t, db, `
INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ('`+ws1+`', 1), ('`+ws2+`', 1);
INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) VALUES (1001, '`+ws1+`', 1, 1), (1002, '`+ws2+`', 1, 1);
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash)
  VALUES (9001, '`+ws1+`', 'Synthetic One', 1, 1, 'ownerhash-one'), (9002, '`+ws2+`', 'Synthetic Two', 1, 1, 'ownerhash-two');
INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at)
  VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', '`+ws1+`', 9001, 'ownerhash-one', 'esi-assets.read_assets.v1', 3, 'active', '\x0102'::bytea, 'rust-key-1', 1, 1),
         ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2', '`+ws2+`', 9002, 'ownerhash-two', 'esi-assets.read_assets.v1', 1, 'needs_reauth', '\x0304'::bytea, 'rust-key-1', 1, 1);
INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', 'inventory', 1);
INSERT INTO grants_sync_state (grant_id, source, error_state) VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', 'assets', 'ok');
INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) VALUES ('`+ws1+`', 9100, 'inventory', 1);
INSERT INTO grants_purge_seq (id, next) VALUES (1, 2) ON CONFLICT DO NOTHING;
INSERT INTO accounts_pending_removals (workspace_id, character_id) VALUES ('`+ws2+`', 9101);

INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope, side, kind, direction, price_threshold, repeat, cooldown_ms, status, created_at, updated_at)
  VALUES ('k1', 1001, 10000002, 34, 'region', 'sell', 'price', 'below', 500, 1, 0, 'active', 1, 1);
`)
	states := []struct {
		state    string
		attempts int
	}{{"pending", 0}, {"pending", 2}, {"sending", 1}, {"sent", 1}, {"failed", 4}, {"suppressed_no_consent", 0}, {"cancelled", 0}}
	for i, s := range states {
		seedNotification(t, db, fmt.Sprintf("ev%d", i), s.state, s.attempts)
	}
	exec(t, db, `
INSERT INTO inventory_reservations (reservation_id, workspace_id, idempotency_key, request_digest, owner_ref, location_id, type_id, quantity, state, created_at, updated_at)
  VALUES ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1', '`+ws1+`', 'r1', 'd', 'trip:1', 60003760, 34, 100, 'active', 1, 1),
         ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2', '`+ws1+`', 'r2', 'd', 'trip:1', 60003760, 35, 10, 'released', 1, 1);
INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ('`+ws1+`', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb3');
INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, version, created_at, updated_at)
  VALUES ('cccccccccccccccccccccccccccccccc', '`+ws1+`', 'Synthetic trip', 'A', 'B', 1, 1, 1);
INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
  VALUES ('dddddddddddddddddddddddddddddddd', 'cccccccccccccccccccccccccccccccc', '`+ws1+`', 'Hold', 1000000, 0);
INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, kind, status, title, isk_in, isk_out, collateral, items_state, version, author, created_at, updated_at, deadline_at)
  VALUES ('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', '`+ws1+`', 'manual', 'courier', 'outstanding', 'Synthetic contract', 0, 12345, 0, 'none', 1, 'tester', 1, 1, 9);
INSERT INTO contracts_reminders (reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state, created_at)
  VALUES ('ffffffffffffffffffffffffffffffff', '`+ws1+`', 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', 9, 3600, 'pending', 1);
`)
	type ob struct{ key, eventType, status, exec, category string }
	rows := []ob{
		{"k-notstarted", "FetchMarketOrders", "pending", "", ""},
		{"k-published-unrun", "EvaluateMarketAlerts", "published", "", ""},
		{"k-send-unrun", "SendNotification", "pending", "", ""},
		{"k-send-retry", "SendNotification", "pending", "retry", ""},
		{"k-send-running", "SendNotification", "published", "running", ""},
		{"k-send-abandoned", "SendNotification", "published", "failed", "Abandoned"},
		{"k-internal-running", "SampleMonitoring", "published", "running", ""},
		{"k-settled", "FetchMarketHistory", "published", "succeeded", ""},
		{"k-dead", "SendNotification", "published", "dead_lettered", ""},
		{"k-pending-but-done", "SyncStaticData", "pending", "succeeded", ""},
		{"k-failed-terminal", "FetchMarketOrders", "failed", "", ""},
	}
	for i, r := range rows {
		exec(t, db, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, $2, 'jobs:maintenance', '{"attempt":0,"payload":{}}', $3, $4, $5, $5)`, fmt.Sprintf("%032x", i+1), r.eventType, r.key, r.status, seedClock)
		if r.exec != "" {
			var cat any
			if r.category != "" {
				cat = r.category
			}
			exec(t, db, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at, error_category, retry_at)
VALUES ($1, 0, $2, $3, 'c', $4, $5, CASE WHEN $4 = 'running' THEN NULL ELSE $5::bigint END, $6, CASE WHEN $4 = 'retry' THEN $5::bigint + 1000 END)`,
				fmt.Sprintf("%032x", i+1), r.eventType, r.key, r.exec, seedClock, cat)
		}
	}
	exec(t, db, fmt.Sprintf(`
INSERT INTO job_completion_guards (idempotency_key) VALUES ('k-settled');
INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at) VALUES
 ('retention', 'maintenance', 'RunRetention', 1, '{}', 600000, %d, 1, 1),
 ('monitoring-sample', 'maintenance', 'SampleMonitoring', 1, '{}', 60000, %d, 1, 1),
 ('grants-sync:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1:assets', 'authrefresh', 'grants.sync', 1, '{}', 3600000, %d, 1, 1),
 ('one-shot', 'maintenance', 'RunRetention', 1, '{}', NULL, %d, 1, 1),
 ('disabled-old', 'maintenance', 'RunRetention', 1, '{}', 1000, 5, 0, 1);`, seedClock-5000, seedClock+5000, seedClock-1, seedClock-9))
}

func seedNotification(t *testing.T, db pgtest.Database, key, state string, attempts int) int64 {
	t.Helper()
	return scalar[int64](t, db, `
WITH e AS (INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
  VALUES ($1, (SELECT alert_id FROM market_alerts_alerts ORDER BY alert_id LIMIT 1), 1001, 'triggered', 400, 1, 'pending', 1) RETURNING event_id),
n AS (INSERT INTO market_alerts_notifications (event_id, state, attempts, updated_at) SELECT event_id, $2, $3, 1 FROM e RETURNING event_id)
SELECT event_id FROM n`, key, state, attempts)
}

// snapshot is a digest of the full content of the named tables, in a stable order, so a test can
// say "nothing changed" without listing columns.
func snapshot(t *testing.T, db pgtest.Database, tables ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	h := sha256.New()
	for _, tb := range tables {
		var body string
		q := fmt.Sprintf(`SELECT COALESCE(string_agg(to_jsonb(x)::text, E'\n' ORDER BY to_jsonb(x)::text), '') FROM %s x`, tb)
		if err := c.QueryRow(ctx, q).Scan(&body); err != nil {
			t.Fatalf("%s: %v", tb, err)
		}
		h.Write([]byte(tb + "\n" + body + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// businessTables are the tables the tool must leave exactly as they were.
var businessTables = []string{
	"accounts_workspaces", "accounts_users", "accounts_characters", "grants_features",
	"grants_pending_purges", "accounts_pending_removals", "market_alerts_alerts", "market_alerts_events",
	"inventory_reservations", "logistics_pending_releases", "logistics_trips", "logistics_holds",
	"contracts_obligations", "contracts_reminders", "job_completion_guards",
}

// touchedTables are the ones a cutover is allowed to change.
var touchedTables = []string{"outbox", "job_executions", "scheduled_jobs", "grants_grants", "grants_sync_state", "market_alerts_notifications"}

func allTables() []string { return append(append([]string{}, businessTables...), touchedTables...) }
