package pgstore_test

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
)

// The sources a feature runs are decided by the composition root; the store only writes and removes
// their schedule rows in the same transaction as the grant (docs/architecture/scheduling.md).
var plan = pgstore.SyncPlan{
	"wallet":    {{Source: "wallet-sync", Interval: 30 * time.Minute}},
	"inventory": {{Source: "inventory-sync", Interval: time.Hour}, {Source: "inventory-extra", Interval: 2 * time.Hour}},
}

type scheduleRow struct {
	Key           string
	Queue         string
	JobType       string
	SchemaVersion int64
	Payload       string
	IntervalMs    int64
	NextRunAt     int64
	Enabled       int64
}

func (r *rig) schedules() []scheduleRow {
	r.t.Helper()
	rows, err := r.raw.Query(context.Background(), `SELECT schedule_key, queue, job_type, schema_version, payload,
COALESCE(interval_ms, 0), next_run_at, enabled FROM scheduled_jobs ORDER BY schedule_key`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []scheduleRow
	for rows.Next() {
		var s scheduleRow
		if err := rows.Scan(&s.Key, &s.Queue, &s.JobType, &s.SchemaVersion, &s.Payload, &s.IntervalMs, &s.NextRunAt, &s.Enabled); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func keys(rows []scheduleRow) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Key)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func newScheduledRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.store.WithSyncPlan(plan)
	return r
}

func TestAConsentSchedulesEachSourceOfItsFeaturesInTheSameTransaction(t *testing.T) {
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	gs, err := r.svc.List(context.Background(), as(ws))
	if err != nil || len(gs) != 1 {
		t.Fatalf("%v %v", gs, err)
	}
	rows := r.schedules()
	if len(rows) != 1 {
		t.Fatalf("schedules = %+v", rows)
	}
	got := rows[0]
	if got.Key != "grants-sync:"+gs[0].ID.String()+":wallet-sync" || got.Queue != "jobs:auth:refresh" || got.JobType != "grants.sync" ||
		got.SchemaVersion != 1 || got.IntervalMs != (30*time.Minute).Milliseconds() || got.NextRunAt != int64(t0) || got.Enabled != 1 {
		t.Errorf("row = %+v", got)
	}
	var payload map[string]any
	dec := json.NewDecoder(strings.NewReader(got.Payload))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload) != 3 || payload["grant_id"] != gs[0].ID.String() || payload["source"] != "wallet-sync" || payload["expected_generation"].(json.Number).String() != "1" {
		t.Errorf("payload = %s", got.Payload)
	}
}

func TestEveryFeatureAndEverySourceOfAGrantIsScheduled(t *testing.T) {
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory", "wallet"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	prefix := "grants-sync:" + gs[0].ID.String() + ":"
	want := prefix + "inventory-extra " + prefix + "inventory-sync " + prefix + "wallet-sync"
	if got := keys(r.schedules()); got != want {
		t.Errorf("keys = %s, want %s", got, want)
	}
}

func TestWithoutAPlanNothingIsScheduled(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	if rows := r.schedules(); len(rows) != 0 {
		t.Errorf("schedules = %+v", rows)
	}
}

func TestAReconsentReplacesTheSchedulesWithThoseOfTheNewGrantAndGeneration(t *testing.T) {
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	rows := r.schedules()
	if len(rows) != 1 || rows[0].Key != "grants-sync:"+gs[0].ID.String()+":wallet-sync" {
		t.Fatalf("schedules = %+v", rows)
	}
	var payload struct {
		Generation int64 `json:"expected_generation"`
	}
	if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil || payload.Generation != 2 {
		t.Errorf("payload = %s (%v)", rows[0].Payload, err)
	}
}

func TestDisconnectingAGrantRemovesItsSchedulesAndOnlyThose(t *testing.T) {
	r := newScheduledRig(t)
	ctx := context.Background()
	ws, other := newWorkspace(t), newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(ws, 101, "owner-1b")
	r.link(other, 200, "owner-2")
	for _, err := range []error{r.consent(ws, 100, "owner-1", "wallet"), r.consent(ws, 101, "owner-1b", "wallet"), r.consent(other, 200, "owner-2", "wallet")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.schedules()); n != 3 {
		t.Fatalf("schedules = %d, want 3", n)
	}
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	if n := len(r.schedules()); n != 2 {
		t.Fatalf("after a disconnect: %d schedules, want 2", n)
	}
	// Erasing the workspace removes every remaining grant of it and its schedules, and no one else's.
	if _, err := r.svc.EraseWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	rows := r.schedules()
	gs, _ := r.svc.List(ctx, as(other))
	if len(rows) != 1 || len(gs) != 1 || rows[0].Key != "grants-sync:"+gs[0].ID.String()+":wallet-sync" {
		t.Errorf("after an erase: %+v", rows)
	}
}

func TestARemovedCharacterTakesItsSchedulesWithIt(t *testing.T) {
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.CharacterRemoved(context.Background(), ws, char(100)); err != nil {
		t.Fatal(err)
	}
	if rows := r.schedules(); len(rows) != 0 {
		t.Errorf("schedules = %+v", rows)
	}
}

func TestAConsentTheStoreRefusesLeavesNoSchedule(t *testing.T) {
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	// The character is linked to another owner when EVE answers: the grant is refused, and so is its schedule.
	if err := r.consent(ws, 100, "someone-else", "wallet"); err == nil {
		t.Fatal("consent accepted for a different owner")
	}
	if rows := r.schedules(); len(rows) != 0 || r.count("grants_grants") != 0 {
		t.Errorf("schedules = %+v", rows)
	}
}
