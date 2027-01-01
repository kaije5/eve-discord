package pgstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

// When the database refuses the delete, the disconnect says so and changes nothing: the grant and its
// schedules stay, nothing is revoked at EVE, nothing is purged.
func TestDisconnectReportsUnavailableWhenTheDeleteFailsAndChangesNothing(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE FUNCTION refuse_grant_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`,
		`CREATE TRIGGER refuse_grant_delete BEFORE DELETE ON grants_grants FOR EACH ROW EXECUTE FUNCTION refuse_grant_delete()`,
	} {
		if _, err := r.raw.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if r.count("grants_grants") != 1 || r.count("grants_features") != 1 || r.count("grants_pending_purges") != 0 {
		t.Fatalf("a refused delete changed something: %d grants, %d features, %d owed", r.count("grants_grants"), r.count("grants_features"), r.count("grants_pending_purges"))
	}
	if len(r.srv.Revoked) != 0 || len(r.purger.calls) != 0 {
		t.Fatalf("revoked %v purged %v", r.srv.Revoked, r.purger.calls)
	}
}

// The number of an owed purge is never reused, and an attempt that read an old row works on what is
// owed now: it cannot settle the newer row without purging what that row owes, and a purge that fails
// leaves it owed.
func TestAnAttemptThatReadAnOldOwedPurgeNeverClearsANewerOne(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	m := r.maintenance(r.vault, nil, 0)
	owe := func() application.Purge {
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Fatal(err)
		}
		r.purger.fail = true
		if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
			t.Fatal(err)
		}
		ps, err := r.store.PendingPurges(ctx)
		if err != nil || len(ps) != 1 {
			t.Fatalf("owed %v %v", ps, err)
		}
		return ps[0]
	}
	old := owe()
	r.purger.fail = false
	if err := m.SweepPurges(ctx); err != nil || r.count("grants_pending_purges") != 0 {
		t.Fatalf("sweep: %v, owed %d", err, r.count("grants_pending_purges"))
	}
	fresh := owe()
	if fresh.Seq <= old.Seq {
		t.Fatalf("purge number went back: %d then %d", old.Seq, fresh.Seq)
	}
	boom := errors.New("purge failed")
	if err := r.store.PurgeOwed(ctx, old, func(context.Context, []string) error { return boom }); !errors.Is(err, boom) || r.count("grants_pending_purges") != 1 {
		t.Fatalf("a failing attempt on the old row must leave the newer one owed: %v, owed %d", err, r.count("grants_pending_purges"))
	}
	var got []string
	if err := r.store.PurgeOwed(ctx, old, func(_ context.Context, f []string) error { got = f; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "inventory" || r.count("grants_pending_purges") != 0 {
		t.Fatalf("the attempt must purge what the newer row owes before settling it: %v, owed %d", got, r.count("grants_pending_purges"))
	}
}

// A worker that waited for the refresh lease refreshes with the credential another process stored
// meanwhile, not the one it read before waiting.
func TestARefreshUsesTheCredentialAnotherProcessStoredWhileWaitingForTheLease(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	newer, err := r.vault.Seal(secret.New("refresh-stored-by-the-other-process"), application.Binding{Grant: gs[0].ID, Workspace: ws, Character: char(100)})
	if err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.leases.onAcquire = func() {
		if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET refresh_ciphertext = $1, key_id = $2`, newer.Bytes, newer.KeyID); err != nil {
			t.Error(err)
		}
	}
	_, _, _ = r.svc.AccessToken(ctx, as(ws), char(100))
	if len(r.sso.seen) != 1 || r.sso.seen[0] != "refresh-stored-by-the-other-process" {
		t.Fatalf("EVE was asked about %v", r.sso.seen)
	}
}

// Erasing a workspace whose purge fails still removes every grant; the purge stays owed and the next
// erasure finishes it.
func TestErasureRetriesAPurgeThatFailedWhenTheGrantWasRemoved(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if _, err := r.svc.EraseWorkspace(ctx, ws); err == nil {
		t.Fatal("a failing purge was reported as done")
	}
	if r.count("grants_grants") != 0 || r.count("grants_pending_purges") != 1 {
		t.Fatalf("grants %d owed %d", r.count("grants_grants"), r.count("grants_pending_purges"))
	}
	r.purger.fail = false
	if n, err := r.svc.EraseWorkspace(ctx, ws); err != nil || n != 0 {
		t.Fatalf("second erasure: %d %v", n, err)
	}
	if r.count("grants_pending_purges") != 0 {
		t.Fatal("the owed purge was not finished")
	}
}

// EVE refusing the authorization code is the user's to retry from the start; EVE being unreachable or
// failing is not a verdict on the request.
func TestAnAuthorizationCodeEVERefusesIsARejectionAndAnOutageIsNot(t *testing.T) {
	for status, wantRejection := range map[int]bool{400: true, 401: true, 403: true, 429: false, 500: false, 503: false} {
		r := newRig(t)
		ws := newWorkspace(t)
		r.link(ws, 100, "owner-1")
		ctx := context.Background()
		r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "Pilot", Owner: "owner-1"})
		u, err := r.svc.StartConsent(ctx, as(ws), char(100), []string{"inventory"})
		if err != nil {
			t.Fatal(err)
		}
		r.srv.TokenStatus = status
		err = r.svc.FinishConsent(ctx, ws, stateOf(t, u), codeFor(t, u))
		if wantRejection {
			rejection(t, err, domain.MsgDeclined)
		} else if !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("status %d: err = %v, want unavailable", status, err)
		}
		if r.count("grants_grants") != 0 {
			t.Fatalf("status %d stored a grant", status)
		}
	}
}
