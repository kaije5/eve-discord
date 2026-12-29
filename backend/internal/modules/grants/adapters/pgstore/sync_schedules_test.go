package pgstore_test

// A feature that syncs data gets one recurring grants.sync schedule per grant and source, written in
// the same transaction as the grant, so a crash never leaves a grant that never syncs or a schedule
// without a grant. The tests read the scheduled_jobs table.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

var inventorySource = pgstore.SyncSource{Name: "inventory-sync", Feature: "inventory", Interval: time.Hour}

type schedule struct {
	Key       string
	Queue     string
	JobType   string
	Payload   map[string]any
	IntervalM int64
	NextRun   int64
}

func (r *rig) schedules() []schedule {
	r.t.Helper()
	rows, err := r.raw.Query(context.Background(),
		`SELECT schedule_key, queue, job_type, payload, COALESCE(interval_ms, 0), next_run_at FROM scheduled_jobs WHERE starts_with(schedule_key, 'grants-sync:') ORDER BY schedule_key`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []schedule
	for rows.Next() {
		var s schedule
		var payload string
		if err := rows.Scan(&s.Key, &s.Queue, &s.JobType, &payload, &s.IntervalM, &s.NextRun); err != nil {
			r.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(payload), &s.Payload); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func TestAConsentSchedulesOneSyncPerSourceOfTheGrantedFeatures(t *testing.T) {
	r := newRig(t, pgstore.WithSyncSources([]pgstore.SyncSource{inventorySource, {Name: "wallet-sync", Feature: "wallet", Interval: 2 * time.Hour}}))
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	got := r.schedules()
	if len(got) != 1 {
		t.Fatalf("a source of a feature that was not granted must not be scheduled: %+v", got)
	}
	s := got[0]
	if s.Key != "grants-sync:"+gs[0].ID.String()+":inventory-sync" || s.JobType != "grants.sync" || s.IntervalM != time.Hour.Milliseconds() || s.NextRun != int64(t0) {
		t.Fatalf("%+v", s)
	}
	if s.Payload["grant_id"] != gs[0].ID.String() || s.Payload["source"] != "inventory-sync" || s.Payload["expected_generation"] != float64(1) || len(s.Payload) != 3 {
		t.Fatalf("payload %v", s.Payload)
	}
}

func TestWithoutSyncSourcesAConsentSchedulesNothing(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if got := r.schedules(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestAReconsentMovesTheScheduleToTheNewGrantAndGeneration(t *testing.T) {
	r := newRig(t, pgstore.WithSyncSources([]pgstore.SyncSource{inventorySource}))
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	for i := 0; i < 2; i++ {
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Fatal(err)
		}
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	got := r.schedules()
	if len(got) != 1 || got[0].Key != "grants-sync:"+gs[0].ID.String()+":inventory-sync" || got[0].Payload["expected_generation"] != float64(2) {
		t.Fatalf("the old grant's schedule must be gone and the new one at generation 2: %+v", got)
	}
}

func TestEveryWayAGrantEndsRemovesItsSchedules(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, pgstore.WithSyncSources([]pgstore.SyncSource{inventorySource}))
	wsA, wsB := newWorkspace(t), newWorkspace(t)
	for _, ch := range []uint64{100, 101, 102} {
		r.link(wsA, ch, "owner-1")
	}
	r.link(wsB, 200, "owner-2")
	for _, ch := range []uint64{100, 101, 102} {
		if err := r.consent(wsA, ch, "owner-1", "inventory"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.consent(wsB, 200, "owner-2", "inventory"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.schedules()); n != 4 {
		t.Fatalf("%d schedules", n)
	}
	if err := r.svc.Disconnect(ctx, as(wsA), char(100)); err != nil {
		t.Fatal(err)
	}
	if n := len(r.schedules()); n != 3 {
		t.Fatalf("disconnect left %d schedules", n)
	}
	if err := r.svc.CharacterRemoved(ctx, wsA, char(101)); err != nil {
		t.Fatal(err)
	}
	if n := len(r.schedules()); n != 2 {
		t.Fatalf("character removal left %d schedules", n)
	}
	if _, err := r.svc.EraseWorkspace(ctx, wsA); err != nil {
		t.Fatal(err)
	}
	left := r.schedules()
	gsB, _ := r.svc.List(ctx, as(wsB))
	if len(left) != 1 || !strings.Contains(left[0].Key, gsB[0].ID.String()) {
		t.Fatalf("erasing one workspace must keep the other's schedule: %+v", left)
	}
}

func TestAGrantThatNeedsConsentAgainStopsSyncing(t *testing.T) {
	r := newRig(t, pgstore.WithSyncSources([]pgstore.SyncSource{inventorySource}))
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.srv.RejectRefresh = true
	gs, _ := r.svc.List(context.Background(), as(ws))
	if err := r.svc.SyncGrant(context.Background(), as(ws), gs[0].ID, "inventory-sync", 1); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	if got := r.schedules(); len(got) != 0 {
		t.Fatalf("a rejected token must stop the schedule: %+v", got)
	}
}

func TestADisconnectDuringASyncPurgesWhatTheSyncJustWrote(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	r.src.onSync = func() {
		if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
			t.Error(err)
		}
	}
	err := r.svc.SyncGrant(ctx, as(ws), gs[0].ID, "inventory-sync", 1)
	if !errors.Is(err, domain.ErrStale) {
		t.Fatalf("a sync whose grant vanished meanwhile must end as stale, got %v", err)
	}
	// The disconnect purged once before the sync committed; the sync purges again after it.
	want := ws.String() + "/100/inventory"
	if len(r.purger.calls) != 2 || r.purger.calls[0] != want || r.purger.calls[1] != want {
		t.Fatalf("purges: %v", r.purger.calls)
	}
}

func TestASyncThatFinishesWhileTheGrantIsStillThereDoesNotPurge(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if err := r.svc.SyncGrant(ctx, as(ws), gs[0].ID, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	if len(r.purger.calls) != 0 {
		t.Fatalf("%v", r.purger.calls)
	}
}
