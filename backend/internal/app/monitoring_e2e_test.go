package app_test

// End-to-end tests of the work-verification sampler (G06.7E): the real scheduler runs the
// SampleMonitoring job against real PostgreSQL and Redis, the clock is manual, and the stored
// history is read back. Every other feature module is off in these worlds, so each test also shows
// that sampling works with modules disabled. No test calls a monitoring route: the process mounts
// none without an authorizer.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	alertsdomain "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

func (w *marketWorld) samples(t *testing.T) int {
	t.Helper()
	return w.count(t, `SELECT COALESCE(SUM(samples), 0)::int FROM monitoring_buckets`)
}

// nextSample advances the manual clock past the longest gap the scheduler leaves between two runs
// (the interval plus a tenth of jitter) and waits until one more sample is stored.
func (w *marketWorld) nextSample(t *testing.T) {
	t.Helper()
	before := w.samples(t)
	w.clk.Advance(67 * time.Second)
	w.waitFor(t, "the next monitoring sample", func() bool { return w.samples(t) > before })
}

func TestTheSampleRunsOnItsScheduleAndStoresOnlyAggregates(t *testing.T) {
	w := newMarketWorld(t)
	if got := w.text(t, `SELECT job_type || '/' || interval_ms::text || '/' || enabled::text FROM scheduled_jobs WHERE schedule_key = 'monitoring-sample'`); got != "SampleMonitoring/60000/1" {
		t.Fatalf("the schedule is %q", got)
	}
	// A real user and alert exist, so a leak of anything personal would have something to leak.
	alice := w.user(t, 111, true)
	w.alert(t, alice, 10_000, alertsdomain.Above)
	w.nextSample(t)
	w.nextSample(t)

	text := w.text(t, `SELECT assessment FROM monitoring_state WHERE id = 1`)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for k := range doc {
		keys[k] = true
	}
	for _, k := range []string{"checked_at", "status", "reasons", "stages", "platform"} {
		if !keys[k] {
			t.Errorf("the assessment lacks %q", k)
		}
		delete(keys, k)
	}
	if len(keys) != 0 {
		t.Errorf("unexpected members in the assessment: %v", keys)
	}
	for _, personal := range []string{"owner", "discord", "workspace", "user", "token", "secret"} {
		if strings.Contains(strings.ToLower(text), personal) {
			t.Errorf("the stored assessment mentions %q", personal)
		}
	}
	if w.samples(t) < 2 {
		t.Fatalf("%d samples", w.samples(t))
	}

	// The metrics carry the fixed families only.
	code, body := get(t, w.r, "/metrics")
	if code != 200 {
		t.Fatalf("%d", code)
	}
	for _, family := range []string{"monitoring_sample_age_seconds", "monitoring_status", "monitoring_open_incidents"} {
		if !strings.Contains(body, family) {
			t.Errorf("/metrics lacks %s", family)
		}
	}
	// No new public route: the monitoring API answers 404 until an authorizer exists, for every path.
	for _, path := range []string{"/api/v1/monitoring", "/api/v1/monitoring/status", "/api/v1/monitoring/incidents", "/api/v1/monitoring/history"} {
		if code, _ := get(t, w.r, path); code != 404 {
			t.Errorf("%s answered %d", path, code)
		}
	}
}

func TestAnOutageShowsAsAGapInTheBucketAndNotAsHealthySamples(t *testing.T) {
	w := newMarketWorld(t)
	w.nextSample(t)
	w.stopApp(t)
	// Ten minutes pass with no process: nothing is sampled, and nothing is invented afterwards.
	before := w.samples(t)
	w.clk.Advance(10 * time.Minute)
	if w.samples(t) != before {
		t.Fatalf("%d samples while the process was down", w.samples(t))
	}
	w.startApp(t)
	w.waitFor(t, "the first sample after the restart", func() bool { return w.samples(t) > before })
	var maxGap int64
	if err := w.conn.QueryRow(t.Context(), `SELECT MAX(max_gap_ms) FROM monitoring_buckets`).Scan(&maxGap); err != nil {
		t.Fatal(err)
	}
	if maxGap < 10*60*1000 {
		t.Fatalf("the outage must show as a gap of at least ten minutes in the bucket, got %d ms", maxGap)
	}
	if w.count(t, `SELECT count(*) FROM monitoring_state`) != 1 {
		t.Fatal("the state is one row")
	}
}

func TestAStalledDeliveryOpensAnIncidentAndItsRecoveryResolvesIt(t *testing.T) {
	w := newMarketWorld(t)
	alice := w.user(t, 111, true)
	aid := w.alert(t, alice, 10_000, alertsdomain.Above)
	// Pause the alert so the evaluator leaves it alone, then leave one crossing whose first
	// delivery was queued and never ran.
	w.sql(t, `UPDATE market_alerts_alerts SET status = 'paused' WHERE alert_id = $1`, int64(aid))
	queued := int64(w.clk.Now())
	var eid int64
	if err := w.conn.QueryRow(t.Context(), `INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ('stalled', $1, 111, 'triggered', 15000, $2, 'pending', $2) RETURNING event_id`, int64(aid), queued).Scan(&eid); err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO market_alerts_notifications (event_id, state, attempts, updated_at) VALUES ($1, 'pending', 0, $2)`, eid, queued)

	w.nextSample(t)
	if n := w.count(t, `SELECT count(*) FROM monitoring_incidents WHERE component = 'delivery' AND resolved_at IS NULL`); n != 0 {
		t.Fatalf("a delivery 67 seconds old is not an incident yet: %d", n)
	}
	w.clk.Advance(6 * time.Minute)
	w.waitFor(t, "an incident for the stalled delivery", func() bool {
		return w.count(t, `SELECT count(*) FROM monitoring_incidents WHERE component = 'delivery' AND reason = 'delivery_overdue' AND resolved_at IS NULL`) == 1
	})
	if got := w.text(t, `SELECT status FROM monitoring_state WHERE id = 1`); got != "failing" {
		t.Fatalf("the system is %s", got)
	}

	// The delivery finishes: the next samples read the work as done, and the incident closes.
	w.sql(t, `UPDATE market_alerts_notifications SET state = 'sent', attempts = 1, updated_at = $2 WHERE event_id = $1`, eid, int64(w.clk.Now()))
	w.nextSample(t)
	w.waitFor(t, "the incident to resolve", func() bool {
		return w.count(t, `SELECT count(*) FROM monitoring_incidents WHERE component = 'delivery' AND resolved_at IS NOT NULL`) == 1
	})
	if n := w.count(t, `SELECT count(*) FROM monitoring_incidents WHERE resolved_at IS NULL`); n != 0 {
		t.Fatalf("%d incidents are still open after recovery", n)
	}
	// One incident, updated in place, never one per sample.
	if n := w.count(t, `SELECT count(*) FROM monitoring_incidents`); n != 1 {
		t.Fatalf("%d incident rows", n)
	}
}
