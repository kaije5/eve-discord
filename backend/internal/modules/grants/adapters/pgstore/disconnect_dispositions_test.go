package pgstore_test

import (
	"context"
	"errors"
	"testing"
)

// A disconnect is the user's decision: EVE being unreachable for the revoke, or the stored credential
// being unreadable, never keeps the grant in the database.
func TestDisconnectStillDeletesWhenTheUpstreamRevokeFails(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.sso.revokeErr = errors.New("EVE is down")
	if err := r.svc.Disconnect(context.Background(), as(ws), char(100)); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if r.count("grants_grants") != 0 || r.count("grants_features") != 0 {
		t.Fatal("the grant survived a failed revoke")
	}
	if len(r.srv.Revoked) != 0 {
		t.Fatal("the fake server was reached although the revoke was made to fail")
	}
}

func TestDisconnectOfAnUnreadableCredentialDeletesWithoutCallingRevoke(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'g1-0badc0de'`); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if r.count("grants_grants") != 0 {
		t.Fatal("an unreadable credential kept its grant")
	}
	if len(r.srv.Revoked) != 0 {
		t.Fatalf("revoked %v: nothing readable to revoke", r.srv.Revoked)
	}
}
