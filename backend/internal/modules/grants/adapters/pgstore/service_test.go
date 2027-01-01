package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

func rejection(t *testing.T, err error, want string) {
	t.Helper()
	var rej *domain.Rejection
	if !errors.As(err, &rej) || rej.Message != want {
		t.Fatalf("want rejection %q, got %v", want, err)
	}
}

func TestFreshConsentStoresASealedGrantWithExactlyTheRequestedScopes(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	gs, err := r.svc.List(context.Background(), as(ws))
	if err != nil || len(gs) != 1 {
		t.Fatalf("%v %v", gs, err)
	}
	g := gs[0]
	if g.Character != char(100) || g.Status != domain.Active || len(g.Features) != 1 || g.Features[0] != "wallet" ||
		strings.Join(g.Scopes, " ") != scopeA+" "+scopeB {
		t.Fatalf("%+v", g)
	}
	var ciphertext []byte
	var keyID string
	if err := r.raw.QueryRow(context.Background(), `SELECT refresh_ciphertext, key_id FROM grants_grants`).Scan(&ciphertext, &keyID); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(keyID, "g1-") || strings.Contains(string(ciphertext), "refresh-") {
		t.Fatalf("credential not sealed: key %q", keyID)
	}
	// Like the reference, the consent keeps no access token: the first use refreshes once (which
	// rotates the stored credential, so parity compares the same refresh token), and the next use
	// is served from the cache without another call to EVE.
	before, _ := r.srv.Counts()
	tok, gen, err := r.svc.AccessToken(context.Background(), as(ws), char(100))
	first, _ := r.srv.Counts()
	if err != nil || tok.Reveal() == "" || gen != 1 || first != before+1 {
		t.Fatalf("token %v gen %d calls %d->%d", err, gen, before, first)
	}
	if _, _, err := r.svc.AccessToken(context.Background(), as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	if again, _ := r.srv.Counts(); again != first {
		t.Fatalf("the refreshed token was not cached: %d -> %d", first, again)
	}
}

func TestConsentRefusals(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, r *rig, ws, other id.Workspace) error
		msg  string
		// revoked: the credential EVE issued must be revoked because nothing was stored.
		revoked bool
	}{
		{"different character returned", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			r.srv.NextLogin(ssotest.Claims{Character: 999, Name: "Other", Owner: "owner-1"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			return r.svc.FinishConsent(context.Background(), ws, stateOf(t, u), codeFor(t, u))
		}, domain.MsgMismatch, true},
		{"different account owns the character now", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "someone-else"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			return r.svc.FinishConsent(context.Background(), ws, stateOf(t, u), codeFor(t, u))
		}, domain.MsgMismatch, true},
		{"missing scope", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			r.sso.trimScopes = true
			r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "owner-1"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"wallet"})
			return r.svc.FinishConsent(context.Background(), ws, stateOf(t, u), codeFor(t, u))
		}, domain.MsgScopes, true},
		{"cancelled at EVE", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			return r.svc.FinishConsent(context.Background(), ws, stateOf(t, u), "")
		}, domain.MsgCancelled, false},
		{"browser has no session", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "owner-1"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			return r.svc.FinishConsent(context.Background(), id.Workspace{}, stateOf(t, u), codeFor(t, u))
		}, domain.MsgSession, false},
		{"browser is signed in to another workspace", func(t *testing.T, r *rig, ws, other id.Workspace) error {
			r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "owner-1"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			return r.svc.FinishConsent(context.Background(), other, stateOf(t, u), codeFor(t, u))
		}, domain.MsgSession, false},
		{"state never issued", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			return r.svc.FinishConsent(context.Background(), ws, "g1.never-issued", "code")
		}, domain.MsgExpired, false},
		{"character unlinked while the user was at EVE", func(t *testing.T, r *rig, ws, _ id.Workspace) error {
			r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "owner-1"})
			u, _ := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
			code := codeFor(t, u)
			r.unlink(100)
			return r.svc.FinishConsent(context.Background(), ws, stateOf(t, u), code)
		}, domain.MsgCharacterGone, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			ws, other := newWorkspace(t), newWorkspace(t)
			r.link(ws, 100, "owner-1")
			r.link(other, 200, "owner-2")
			err := c.run(t, r, ws, other)
			rejection(t, err, c.msg)
			if n := r.count("grants_grants"); n != 0 {
				t.Fatalf("%d grants stored after a refused consent", n)
			}
			if c.revoked && len(r.srv.Revoked) != 1 {
				t.Fatalf("the credential EVE issued was not revoked: %v", r.srv.Revoked)
			}
			if !c.revoked && len(r.srv.Revoked) != 0 {
				t.Fatalf("revoked something that was never issued: %v", r.srv.Revoked)
			}
			// Whatever happened, the state is spent.
			if len(r.oneTime.m) != 0 {
				t.Fatalf("pending consent left behind: %d", len(r.oneTime.m))
			}
		})
	}
}

func TestAConsentStateIsSingleUseAndAForeignSessionNeverReachesEVE(t *testing.T) {
	r := newRig(t)
	ws, other := newWorkspace(t), newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(other, 200, "owner-2")
	r.srv.NextLogin(ssotest.Claims{Character: 100, Name: "P", Owner: "owner-1"})
	u, err := r.svc.StartConsent(context.Background(), as(ws), char(100), []string{"inventory"})
	if err != nil {
		t.Fatal(err)
	}
	state, code := stateOf(t, u), codeFor(t, u)
	// The browser of another workspace comes back first: refused, and the state is burnt, so the
	// rightful browser cannot finish with it either.
	rejection(t, r.svc.FinishConsent(context.Background(), other, state, code), domain.MsgSession)
	if tokenCalls, _ := r.srv.Counts(); tokenCalls != 0 {
		t.Fatalf("EVE was asked to exchange a code for a foreign browser (%d calls)", tokenCalls)
	}
	rejection(t, r.svc.FinishConsent(context.Background(), ws, state, code), domain.MsgExpired)
	if r.count("grants_grants") != 0 {
		t.Fatal("a grant was stored")
	}
}

func TestStartConsentRefusals(t *testing.T) {
	r := newRig(t)
	ws, other := newWorkspace(t), newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(ws, 101, "")
	r.link(other, 200, "owner-2")
	ctx := context.Background()
	for name, tc := range map[string]struct {
		ch       uint64
		features []string
		want     error
		msg      string
	}{
		"character of another workspace": {200, []string{"inventory"}, domain.ErrNotFound, ""},
		"character that is nowhere":      {300, []string{"inventory"}, domain.ErrNotFound, ""},
		"unknown feature":                {100, []string{"teleport"}, nil, domain.MsgUnknownFeature},
		"no feature":                     {100, nil, nil, domain.MsgUnknownFeature},
		"owner never confirmed":          {101, []string{"inventory"}, nil, domain.MsgOwnerUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.svc.StartConsent(ctx, as(ws), char(tc.ch), tc.features)
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%v", err)
			}
			if tc.msg != "" {
				rejection(t, err, tc.msg)
			}
		})
	}
	if len(r.oneTime.m) != 0 {
		t.Fatal("a refused start stored a pending consent")
	}
}

func TestReconsentReplacesTheGrantRevokesTheOldCredentialAndAdvancesTheGeneration(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	first, _ := r.svc.List(ctx, as(ws))
	if err := r.consent(ws, 100, "owner-1", "wallet"); err != nil {
		t.Fatal(err)
	}
	second, _ := r.svc.List(ctx, as(ws))
	if len(second) != 1 || second[0].ID == first[0].ID || second[0].Features[0] != "wallet" {
		t.Fatalf("%+v -> %+v", first, second)
	}
	g, err := r.svc.Lookup(ctx, second[0].ID)
	if err != nil || g.Generation != 2 {
		t.Fatalf("generation %d %v", g.Generation, err)
	}
	if _, err := r.svc.Lookup(ctx, first[0].ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("old grant id still resolves: %v", err)
	}
	if len(r.srv.Revoked) != 1 {
		t.Fatalf("the replaced refresh token must be revoked at EVE: %v", r.srv.Revoked)
	}
	if r.count("grants_features") != 1 {
		t.Fatal("features of the old grant remain")
	}
}

func expire(r *rig) { r.clk.Advance(30 * time.Minute) }

func TestAnExpiredAccessTokenIsRefreshedOnceAndTheRotatedCredentialIsStored(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	var before []byte
	_ = r.raw.QueryRow(ctx, `SELECT refresh_ciphertext FROM grants_grants`).Scan(&before)
	expire(r)
	t1, gen, err := r.svc.AccessToken(ctx, as(ws), char(100))
	if err != nil || gen != 1 {
		t.Fatalf("%v %d", err, gen)
	}
	t2, _, err := r.svc.AccessToken(ctx, as(ws), char(100))
	if err != nil || t1.Reveal() != t2.Reveal() {
		t.Fatalf("second call must serve the cached token: %v", err)
	}
	if r.sso.refreshes != 1 {
		t.Fatalf("%d refreshes", r.sso.refreshes)
	}
	var after []byte
	_ = r.raw.QueryRow(ctx, `SELECT refresh_ciphertext FROM grants_grants`).Scan(&after)
	if string(before) == string(after) {
		t.Fatal("the rotated refresh token was not stored")
	}
	if len(r.leases.taken) != 1 || !strings.HasPrefix(r.leases.taken[0], "grants-refresh:") {
		t.Fatalf("no per-grant lease: %v", r.leases.taken)
	}
	if len(r.leases.held) != 0 {
		t.Fatal("lease not released")
	}
	// The stored credential still opens: a second expiry refreshes again with the rotated token.
	expire(r)
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("rotated credential unusable: %v", err)
	}
}

func TestARefreshInProgressElsewhereIsBusyAndNeverCallsEVE(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	g, _ := r.svc.List(ctx, as(ws))
	expire(r)
	r.leases.hold("grants-refresh:" + g[0].ID.String())
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrBusy) {
		t.Fatalf("%v", err)
	}
	if r.sso.refreshes != 0 {
		t.Fatal("refreshed without the lease")
	}
}

func TestEVERejectingTheRefreshTokenNeedsReauthAndLaterCallsDoNotRetry(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.srv.RejectRefresh = true
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if gs[0].Status != domain.NeedsReauth {
		t.Fatalf("status %s", gs[0].Status)
	}
	calls := r.sso.refreshes
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrNeedsReauth) || r.sso.refreshes != calls {
		t.Fatalf("retried a rejected credential: %v", err)
	}
	// A fresh consent makes the grant usable again.
	r.srv.RejectRefresh = false
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("not usable after fresh consent: %v", err)
	}
}

func TestAnUpstreamOutageDuringRefreshKeepsTheGrantActive(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.srv.TokenStatus = 503
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if gs[0].Status != domain.Active {
		t.Fatalf("an outage downgraded the grant to %s", gs[0].Status)
	}
	r.srv.TokenStatus = 0
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("recovery: %v", err)
	}
}

func TestARefreshAnswerForAnotherAccountNeverActivatesTheGrant(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.sso.otherOwner = "owner-2" // the character was transferred to another EVE account
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	// ADR 0029: the grant is deleted and its data purged (see owner_change_test.go).
	if gs, _ := r.svc.List(ctx, as(ws)); len(gs) != 0 {
		t.Fatalf("grant still listed: %+v", gs)
	}
}

func TestDisconnectDuringARefreshRevokesTheNewTokenAndStoresNothing(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.sso.onRefresh = func() {
		if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
			t.Errorf("disconnect: %v", err)
		}
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	if r.count("grants_grants") != 0 {
		t.Fatal("grant resurrected by a stale refresh")
	}
	// Disconnect revoked the old credential; the refresh token EVE issued meanwhile is revoked too.
	if len(r.srv.Revoked) != 2 {
		t.Fatalf("revoked %v", r.srv.Revoked)
	}
}

func TestAReconsentDuringARefreshMakesTheOlderRefreshResultStale(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.sso.onRefresh = func() {
		r.sso.onRefresh = nil
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Errorf("reconsent: %v", err)
		}
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if len(gs) != 1 || gs[0].Status != domain.Active {
		t.Fatalf("%+v", gs)
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("the new grant must work: %v", err)
	}
}

func TestACredentialSealedByTheRustBackendIsNeverOpenedAndNeedsReauth(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	gid := id.Random{}.Hex()
	// A row as the Rust backend wrote it: eight hex digits as key id.
	if _, err := r.raw.Exec(context.Background(), `INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at)
VALUES ($1, $2, 100, 'owner-1', $3, 1, 'active', '\x0102030405', 'deadbeef', 1, 1)`, gid, ws.String(), scopeA); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec(context.Background(), `INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ($1, 'inventory', 1)`, gid); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.svc.AccessToken(context.Background(), as(ws), char(100)); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	if r.sso.refreshes != 0 {
		t.Fatal("EVE was called with a credential Go cannot open")
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	if gs[0].Status != domain.NeedsReauth {
		t.Fatal("legacy grant not marked for consent again")
	}
}

func TestAnUnknownOrTamperedCredentialFailsClosedWithoutTouchingTheRow(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'g1-0badc0de'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("unknown key: %v", err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if gs[0].Status != domain.Active {
		t.Fatal("a missing key must not look like a revoked consent")
	}
}

func TestACiphertextMovedToAnotherGrantDoesNotOpen(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(ws, 101, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if err := r.consent(ws, 101, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET refresh_ciphertext = (SELECT refresh_ciphertext FROM grants_grants WHERE character_id = 101) WHERE character_id = 100`); err != nil {
		t.Fatal(err)
	}
	expire(r)
	if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	if r.sso.refreshes != 0 {
		t.Fatal("a ciphertext bound to another grant was used")
	}
}

func TestWorkspacesNeverSeeEachOthersGrantsTokensOrDisconnects(t *testing.T) {
	r := newRig(t)
	wsA, wsB := newWorkspace(t), newWorkspace(t)
	r.link(wsA, 100, "owner-1")
	r.link(wsB, 200, "owner-2")
	ctx := context.Background()
	if err := r.consent(wsA, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	if err := r.consent(wsB, 200, "owner-2", "inventory"); err != nil {
		t.Fatal(err)
	}
	gsB, _ := r.svc.List(ctx, as(wsB))
	if len(gsB) != 1 || gsB[0].Character != char(200) {
		t.Fatalf("%+v", gsB)
	}
	if _, _, err := r.svc.AccessToken(ctx, as(wsB), char(100)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("workspace B reached A's character: %v", err)
	}
	if err := r.svc.Disconnect(ctx, as(wsB), char(100)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	gsA, _ := r.svc.List(ctx, as(wsA))
	if len(gsA) != 1 {
		t.Fatal("a foreign disconnect removed a grant")
	}
	// A job payload that names A's grant, carried by B's actor, finds nothing.
	if err := r.svc.SyncGrant(ctx, as(wsB), gsA[0].ID, "inventory-sync", 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if len(r.src.calls) != 0 {
		t.Fatal("source ran for a foreign grant")
	}
}

func TestDisconnectRevokesDeletesAndPurgesAndAFailingPurgeStaysOwed(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory", "wallet"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatalf("disconnect itself must succeed: %v", err)
	}
	if r.count("grants_grants") != 0 || r.count("grants_features") != 0 || len(r.srv.Revoked) != 1 {
		t.Fatal("grant not removed or not revoked")
	}
	if r.count("grants_pending_purges") != 1 {
		t.Fatal("the owed purge was not recorded")
	}
	if err := r.svc.RunPurges(ctx); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	r.purger.fail = false
	if err := r.svc.RunPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if r.count("grants_pending_purges") != 0 || len(r.purger.calls) != 1 || !strings.HasSuffix(r.purger.calls[0], "/inventory,wallet") {
		t.Fatalf("purges: %v", r.purger.calls)
	}
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second disconnect: %v", err)
	}
}

func TestWorkspaceErasureRemovesEveryGrantAndPurgesWhateverThePurgerFeatureSwitches(t *testing.T) {
	r := newRig(t)
	wsA, wsB := newWorkspace(t), newWorkspace(t)
	r.link(wsA, 100, "owner-1")
	r.link(wsA, 101, "owner-1")
	r.link(wsB, 200, "owner-2")
	ctx := context.Background()
	for _, c := range []struct {
		ws    id.Workspace
		ch    uint64
		owner string
	}{{wsA, 100, "owner-1"}, {wsA, 101, "owner-1"}, {wsB, 200, "owner-2"}} {
		if err := r.consent(c.ws, c.ch, c.owner, "inventory"); err != nil {
			t.Fatal(err)
		}
	}
	n, err := r.svc.EraseWorkspace(ctx, wsA)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if r.count("grants_grants") != 1 || len(r.purger.calls) != 2 || r.count("grants_pending_purges") != 0 {
		t.Fatalf("grants left: %d, purges %v", r.count("grants_grants"), r.purger.calls)
	}
	left, _ := r.svc.List(ctx, as(wsB))
	if len(left) != 1 {
		t.Fatal("another workspace lost its grant")
	}
	if len(r.srv.Revoked) != 2 {
		t.Fatalf("revoked %v", r.srv.Revoked)
	}
	if n, err := r.svc.EraseWorkspace(ctx, wsA); err != nil || n != 0 {
		t.Fatalf("repeat erase: %d %v", n, err)
	}
}

func TestCharacterRemovalDropsItsGrantAndFinishesAnOwedPurge(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if err := r.svc.CharacterRemoved(ctx, ws, char(100)); err != nil {
		t.Fatal(err)
	}
	if r.count("grants_pending_purges") != 1 {
		t.Fatal("purge not owed")
	}
	// Accounts retries the hook later; there is no grant left but the purge is still owed.
	r.purger.fail = false
	if err := r.svc.CharacterRemoved(ctx, ws, char(100)); err != nil {
		t.Fatal(err)
	}
	if r.count("grants_pending_purges") != 0 || len(r.purger.calls) != 1 {
		t.Fatalf("%v", r.purger.calls)
	}
}

func TestSyncGrantEntryPoint(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	g, _ := r.svc.List(ctx, as(ws))
	gid := g[0].ID

	if err := r.svc.SyncGrant(ctx, as(ws), gid, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	if len(r.src.calls) != 1 || r.src.calls[0].ws != ws || r.src.calls[0].ch != char(100) || r.src.calls[0].token == "" {
		t.Fatalf("%+v", r.src.calls)
	}
	for name, tc := range map[string]struct {
		source string
		gen    int64
		want   error
	}{
		"job scheduled for an older grant": {"inventory-sync", 0, domain.ErrStale},
		"job from a newer grant":           {"inventory-sync", 7, domain.ErrStale},
		"unknown source":                   {"nope", 1, domain.ErrNotFound},
	} {
		if err := r.svc.SyncGrant(ctx, as(ws), gid, tc.source, tc.gen); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A source of a feature the grant did not enable does not run.
	r.src.feat = "wallet"
	if err := r.svc.SyncGrant(ctx, as(ws), gid, "inventory-sync", 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	r.src.feat = "inventory"
	if len(r.src.calls) != 1 {
		t.Fatalf("source ran when it should not: %d", len(r.src.calls))
	}
	// A grant that needs consent does not sync.
	expire(r)
	r.srv.RejectRefresh = true
	if err := r.svc.SyncGrant(ctx, as(ws), gid, "inventory-sync", 1); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	if err := r.svc.SyncGrant(ctx, as(ws), gid, "inventory-sync", 1); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	if len(r.src.calls) != 1 {
		t.Fatal("source ran without a valid grant")
	}
}

func TestSyncGrantDropsAJobWhoseGrantWasReplacedWhileItWaited(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	old, _ := r.svc.List(ctx, as(ws))
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	// The job still names the old grant id: it is gone.
	if err := r.svc.SyncGrant(ctx, as(ws), old[0].ID, "inventory-sync", 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	// And a job that was scheduled with the new id but the old generation is stale.
	now, _ := r.svc.List(ctx, as(ws))
	if err := r.svc.SyncGrant(ctx, as(ws), now[0].ID, "inventory-sync", 1); !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	if len(r.src.calls) != 0 {
		t.Fatal("stale job ran")
	}
}

func TestNoTokenOrSecretAppearsInErrors(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	expire(r)
	r.srv.TokenStatus = 500
	_, _, err := r.svc.AccessToken(ctx, as(ws), char(100))
	if err == nil {
		t.Fatal("expected failure")
	}
	for _, s := range []string{"refresh-", "test-secret", "Bearer", "eyJ"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error leaks %q: %v", s, err)
		}
	}
}

func TestStoreContracts(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	r.link(ws, 101, "")
	ctx := context.Background()
	// Owner lookups: linked with owner, linked without, missing.
	if o, ok, err := r.store.Owner(ctx, ws, char(100)); err != nil || !ok || o != "owner-1" {
		t.Fatalf("%q %v %v", o, ok, err)
	}
	if o, ok, err := r.store.Owner(ctx, ws, char(101)); err != nil || !ok || o != "" {
		t.Fatalf("%q %v %v", o, ok, err)
	}
	if _, ok, err := r.store.Owner(ctx, ws, char(555)); err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	// Connect refuses a character whose recorded owner differs, and one that is not linked.
	sealed := application.Sealed{KeyID: "g1-00000000", Bytes: []byte{1}}
	gid, _ := id.ParseGrant(id.Random{}.Hex())
	for _, owner := range []string{"someone-else", ""} {
		_, _, err := r.store.Connect(ctx, application.NewGrant{ID: gid, Workspace: ws, Character: char(100), OwnerHash: owner, Scopes: []string{scopeA}, Features: []string{"inventory"}, Sealed: sealed, Now: t0})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("owner %q: %v", owner, err)
		}
	}
	granted, prev, err := r.store.Connect(ctx, application.NewGrant{ID: gid, Workspace: ws, Character: char(100), OwnerHash: "owner-1", Scopes: []string{scopeA}, Features: []string{"inventory"}, Sealed: sealed, Now: t0})
	if err != nil || prev != nil || granted.Generation != 1 {
		t.Fatalf("%+v %v %v", granted, prev, err)
	}
	// SaveRefresh and MarkNeedsReauth are fenced by generation.
	if ok, err := r.store.SaveRefresh(ctx, gid, 2, sealed, t0); err != nil || ok {
		t.Fatalf("stale save accepted: %v %v", ok, err)
	}
	if ok, err := r.store.MarkNeedsReauth(ctx, gid, 2, t0); err != nil || ok {
		t.Fatalf("stale mark accepted: %v %v", ok, err)
	}
	if ok, err := r.store.MarkNeedsReauth(ctx, gid, 1, t0); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, err := r.store.SaveRefresh(ctx, gid, 1, sealed, t0); err != nil || ok {
		t.Fatalf("a grant that needs consent must not take a new credential: %v %v", ok, err)
	}
	// A purge recorded again after it was read is not settled by the older settle.
	if _, err := r.store.Disconnect(ctx, ws, char(100)); err != nil {
		t.Fatal(err)
	}
	pending, err := r.store.PendingPurges(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("%v %v", pending, err)
	}
	gid2, _ := id.ParseGrant(id.Random{}.Hex())
	if _, _, err := r.store.Connect(ctx, application.NewGrant{ID: gid2, Workspace: ws, Character: char(100), OwnerHash: "owner-1", Scopes: []string{scopeA}, Features: []string{"wallet"}, Sealed: sealed, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Disconnect(ctx, ws, char(100)); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SettlePurge(ctx, pending[0]); err != nil {
		t.Fatal(err)
	}
	again, _ := r.store.PendingPurges(ctx)
	if len(again) != 1 || strings.Join(again[0].Features, ",") != "inventory,wallet" {
		t.Fatalf("a newer purge was settled by an older read: %+v", again)
	}
	if err := r.store.SettlePurge(ctx, again[0]); err != nil {
		t.Fatal(err)
	}
	if left, _ := r.store.PendingPurges(ctx); len(left) != 0 {
		t.Fatalf("%v", left)
	}
}

func TestConcurrentConsentsForOneCharacterLeaveOneGrant(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	done := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() {
			sealed := application.Sealed{KeyID: "g1-00000000", Bytes: []byte{1}}
			gid, _ := id.ParseGrant(id.Random{}.Hex())
			_, _, err := r.store.Connect(ctx, application.NewGrant{ID: gid, Workspace: ws, Character: char(100), OwnerHash: "owner-1", Scopes: []string{scopeA}, Features: []string{"inventory"}, Sealed: sealed, Now: t0})
			done <- err
		}()
	}
	for i := 0; i < 6; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if r.count("grants_grants") != 1 || r.count("grants_features") != 1 {
		t.Fatalf("grants %d features %d", r.count("grants_grants"), r.count("grants_features"))
	}
	var gen int64
	if err := r.raw.QueryRow(ctx, `SELECT generation FROM grants_grants`).Scan(&gen); err != nil || gen != 6 {
		t.Fatalf("generation %d %v", gen, err)
	}
}

func TestDisconnectByGrantIdIsScopedToTheActorsWorkspace(t *testing.T) {
	r := newRig(t)
	wsA, wsB := newWorkspace(t), newWorkspace(t)
	r.link(wsA, 100, "owner-1")
	r.link(wsB, 200, "owner-2")
	ctx := context.Background()
	for _, c := range []struct {
		ws    id.Workspace
		ch    uint64
		owner string
	}{{wsA, 100, "owner-1"}, {wsB, 200, "owner-2"}} {
		if err := r.consent(c.ws, c.ch, c.owner, "inventory"); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := r.svc.List(ctx, as(wsA))
	if err := r.svc.DisconnectGrant(ctx, as(wsB), a[0].ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if r.count("grants_grants") != 2 {
		t.Fatal("a foreign grant id removed a grant")
	}
	if err := r.svc.DisconnectGrant(ctx, as(wsA), a[0].ID); err != nil {
		t.Fatal(err)
	}
	if r.count("grants_grants") != 1 {
		t.Fatal("grant not removed")
	}
	if err := r.svc.DisconnectGrant(ctx, as(wsA), a[0].ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("repeat: %v", err)
	}
}
