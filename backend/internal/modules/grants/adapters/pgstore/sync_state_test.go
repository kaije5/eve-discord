package pgstore_test

import (
	"context"
	"testing"
)

// The grants list shows one entry per registered source of the grant's features, with the recorded
// sync state; a source that never ran shows as ok with no times, as the reference does, and a
// workspace sees only its own grants' rows.
func TestTheGrantListShowsEachSourceWithItsRecordedSyncState(t *testing.T) {
	r := newRig(t)
	ws, other := newWorkspace(t), newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(other, 200, "owner-2")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if err := r.consent(other, 200, "owner-2", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, err := r.svc.List(ctx, as(ws))
	if err != nil || len(gs) != 1 || len(gs[0].Sources) != 1 {
		t.Fatalf("list: %+v %v", gs, err)
	}
	if s := gs[0].Sources[0]; s.Source != "inventory-sync" || s.State != "ok" || s.LastCompleteAt != nil || s.NextEligibleAt != nil {
		t.Fatalf("a source that never ran: %+v", s)
	}
	if _, err := r.raw.Exec(ctx, `INSERT INTO grants_sync_state (grant_id, source, last_complete_at, last_attempt_at, next_eligible_at, error_state, failures)
VALUES ($1, 'inventory-sync', 1000, 2000, 3000, 'rate_limited', 1)`, gs[0].ID.String()); err != nil {
		t.Fatal(err)
	}
	gs, _ = r.svc.List(ctx, as(ws))
	s := gs[0].Sources[0]
	if s.State != "rate_limited" || s.LastCompleteAt == nil || int64(*s.LastCompleteAt) != 1000 || s.NextEligibleAt == nil || int64(*s.NextEligibleAt) != 3000 {
		t.Fatalf("a recorded state: %+v", s)
	}
	others, _ := r.svc.List(ctx, as(other))
	if len(others) != 1 || others[0].Sources[0].State != "ok" || others[0].Sources[0].LastCompleteAt != nil {
		t.Fatalf("another workspace saw this one's state: %+v", others)
	}
}
