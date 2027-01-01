package pgstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

// ADR 0029: an owner transfer deletes the credentials in one transaction, revokes at EVE and purges
// what each source stored. A credential that EVE says now belongs to another account or character
// is not kept in a "needs consent" state: the data it imported belongs to nobody the workspace may
// keep.
func TestAnOwnerChangeFoundOnRefreshDeletesTheGrantAndPurgesWhatSourcesStored(t *testing.T) {
	for name, set := range map[string]func(*rig){
		"another account":   func(r *rig) { r.sso.otherOwner = "owner-2" },
		"another character": func(r *rig) { r.sso.otherChar = 42 },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ws := newWorkspace(t)
			r.link(ws, 100, "owner-1")
			ctx := context.Background()
			if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
				t.Fatal(err)
			}
			expire(r)
			set(r)
			if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrNeedsReauth) {
				t.Fatalf("err = %v", err)
			}
			if r.count("grants_grants") != 0 || r.count("grants_features") != 0 {
				t.Fatal("the grant outlived an owner change")
			}
			if len(r.purger.calls) != 1 || r.count("grants_pending_purges") != 0 {
				t.Fatalf("purges %v, owed %d", r.purger.calls, r.count("grants_pending_purges"))
			}
			// The credential that was stored and the one EVE just issued are both revoked.
			if len(r.srv.Revoked) != 2 {
				t.Fatalf("revoked %d tokens, want 2", len(r.srv.Revoked))
			}
		})
	}
}

func TestAnOwnerChangeWithAFailingPurgeKeepsTheDataOwedUntilTheNextRun(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.sso.otherOwner = "owner-2"
	r.purger.fail = true
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err == nil {
		t.Fatal("a token was handed out for a transferred character")
	}
	if r.count("grants_grants") != 0 || r.count("grants_pending_purges") != 1 {
		t.Fatalf("grants %d owed %d", r.count("grants_grants"), r.count("grants_pending_purges"))
	}
	r.purger.fail = false
	if err := r.svc.RunPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if r.count("grants_pending_purges") != 0 {
		t.Fatal("the owed purge was not finished")
	}
}

func TestAnOwnerChangeFoundAfterAReconnectDoesNotRemoveTheNewConnection(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.sso.otherOwner = "owner-2"
	r.sso.onRefresh = func() {
		r.sso.otherOwner = "" // the reconnect below is a normal consent
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Errorf("reconnect: %v", err)
		}
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err == nil {
		t.Fatal("a token was handed out from a stale refresh")
	}
	if r.count("grants_grants") != 1 {
		t.Fatal("the new connection was removed by a stale owner-change finding")
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if len(gs) != 1 || gs[0].Status != domain.Active {
		t.Fatalf("grants after the reconnect: %+v", gs)
	}
	if len(r.purger.calls) != 0 {
		t.Fatalf("purged %v although the reconnect owns the data", r.purger.calls)
	}
}
