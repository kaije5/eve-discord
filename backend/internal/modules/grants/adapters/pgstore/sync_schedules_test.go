package pgstore_test

// A disconnect that runs while a source is still writing leaves data for a character without a
// grant; the grants service purges again after the sync. A grant that needs consent again stops
// syncing. Schedule writing itself is covered in schedules_test.go.

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

func TestAGrantThatNeedsConsentAgainStopsSyncing(t *testing.T) {
	r := newScheduledRig(t)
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
	got := r.schedules()
	if len(got) == 0 {
		t.Fatal("the schedules stay in place, as in the reference")
	}
	for _, s := range got {
		if s.Enabled != 0 {
			t.Fatalf("a rejected token must switch the schedule off: %+v", s)
		}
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
