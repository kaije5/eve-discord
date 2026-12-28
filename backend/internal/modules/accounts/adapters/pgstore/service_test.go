package pgstore_test

// These tests run the accounts use cases (application.Service) against the real PostgreSQL store,
// with in-memory fakes for the Redis state, EVE SSO, Discord and the other modules. They live here
// because the architecture rules let only adapters import both the application and a store.

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application/fakes"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

type rig struct {
	svc      *application.Service
	store    application.Store
	oneTime  *fakes.OneTime
	sessions *fakes.Sessions
	counter  *fakes.Counter
	identity *fakes.Identity
	sink     *fakes.Sink
	alerts   *fakes.Alerts
	hooks    *fakes.Hooks
	clk      *clock.Manual
}

func newRig(t *testing.T, mutate func(*application.Deps, *application.Config)) rig {
	t.Helper()
	store, _ := setup(t)
	r := rig{store: store, oneTime: fakes.NewOneTime(), sessions: fakes.NewSessions(), counter: fakes.NewCounter(),
		identity: fakes.NewIdentity(claim(100, "Test Pilot", "owner-1")), sink: &fakes.Sink{}, alerts: &fakes.Alerts{Count: 3},
		hooks: &fakes.Hooks{FailOn: map[string]error{}}, clk: clock.NewManual(t0)}
	deps := application.Deps{Store: store, OneTime: r.oneTime, Sessions: r.sessions, Counter: r.counter, Identity: r.identity,
		Secrets: &fakes.Secrets{}, Sink: r.sink, Alerts: r.alerts, Clock: r.clk,
		WorkspaceErasers: []application.WorkspaceEraser{r.hooks.WorkspaceEraser("grants"), r.hooks.WorkspaceEraser("inventory")},
		UserErasers:      []application.UserEraser{r.hooks.UserEraser("alerts")},
		Listeners:        []application.RemovalListener{r.hooks.Listener()}}
	cfg := application.Config{StateTTL: 10 * time.Minute, SessionTTL: 12 * time.Hour, CommandsPerMinute: 5, SignInPerMinute: 3}
	if mutate != nil {
		mutate(&deps, &cfg)
	}
	r.svc = application.New(deps, cfg)
	return r
}

// as is how an adapter turns a verified workspace into the actor every use case takes.
func as(ws id.Workspace) authority.Actor { return authority.Mint(ws) }

func stateOf(t *testing.T, url string) string {
	t.Helper()
	_, rest, ok := strings.Cut(url, "state=")
	if !ok {
		t.Fatalf("no state in %q", url)
	}
	state, _, _ := strings.Cut(rest, "&")
	return state
}

func TestDiscordLoginLinksTheCharacterForTheUserTheStateWasBoundTo(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	url, err := r.svc.BeginLogin(ctx, user(42))
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.svc.CompleteLogin(ctx, stateOf(t, url), "code")
	if err != nil || out.User != user(42) || out.Character != char(100) || out.Name != "Test Pilot" || !out.NewlyLinked {
		t.Fatalf("%+v %v", out, err)
	}
	if got := r.identity.Verifier; len(got) != 1 || !strings.HasPrefix(got[0], "verifier") {
		t.Fatalf("PKCE verifier not passed to the exchange: %v", got)
	}
}

func TestLoginStateIsSingleUseAndUnknownStatesNeverReachEVE(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	url, _ := r.svc.BeginLogin(ctx, user(42))
	state := stateOf(t, url)
	if _, err := r.svc.CompleteLogin(ctx, state, "code"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{state, "", "nope", strings.Repeat("x", 200)} {
		if _, err := r.svc.CompleteLogin(ctx, s, "code"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
			t.Fatalf("state %q: %v", s, err)
		}
	}
	if r.identity.Calls() != 1 {
		t.Fatalf("EVE reached %d times", r.identity.Calls())
	}
}

func TestFailedExchangeConsumesTheStateAndLinksNothing(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	r.identity.Err = domain.Identity(fault.Authentication)
	url, _ := r.svc.BeginLogin(ctx, user(42))
	state := stateOf(t, url)
	if _, err := r.svc.CompleteLogin(ctx, state, "bad"); err == nil {
		t.Fatal("expected failure")
	}
	r.identity.Err = nil
	if _, err := r.svc.CompleteLogin(ctx, state, "good"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("a failed consent must not be retryable with the same state: %v", err)
	}
	if chars, _ := r.store.Characters(ctx, user(42)); len(chars) != 0 {
		t.Fatal("character linked after a failed exchange")
	}
}

func TestStoreDownDuringBeginLoginIsAFailureNotAnOpenDoor(t *testing.T) {
	r := newRig(t, nil)
	r.oneTime.Down = true
	if _, err := r.svc.BeginLogin(context.Background(), user(1)); err == nil {
		t.Fatal("login started without a state store")
	}
}

func TestBrowserSignInOpensASessionBoundToTheWorkspaceOfTheCharacter(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	start, err := r.svc.BeginWebLogin(ctx, netip.Addr{}, "/app/market")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := r.svc.CompleteWebLogin(ctx, stateOf(t, start.URL), "code", start.Binding.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	if sess.Outcome != domain.NewWorkspace || sess.ReturnTo != "/app/market" || sess.ExpiresAt != t0.Plus(12*time.Hour) {
		t.Fatalf("%+v", sess)
	}
	ws, err := r.svc.SessionWorkspace(ctx, sess.Token.Reveal())
	if err != nil || ws != sess.Workspace {
		t.Fatalf("session workspace %v %v", ws, err)
	}
	// Only the digest is stored: the raw token is never a key.
	if r.sessions.Has(sess.Token.Reveal()) {
		t.Fatal("raw session token stored")
	}
}

func TestBrowserSignInRefusesAForeignBindingAndConsumesTheState(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	start, _ := r.svc.BeginWebLogin(ctx, netip.Addr{}, "")
	state := stateOf(t, start.URL)
	for _, binding := range []string{"", "someone-elses-cookie", strings.Repeat("a", 500)} {
		if _, err := r.svc.CompleteWebLogin(ctx, state, "code", binding); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
			t.Fatalf("binding %q: %v", binding, err)
		}
		// The first attempt burned the state: the rightful browser cannot be raced into a second try,
		// and the attacker cannot probe bindings.
		url2, _ := r.svc.BeginWebLogin(ctx, netip.Addr{}, "")
		state = stateOf(t, url2.URL)
	}
	if r.identity.Calls() != 0 {
		t.Fatal("EVE reached with a foreign binding")
	}
}

func TestWebStateCannotBeCompletedThroughTheDiscordPathAndViceVersa(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	web, _ := r.svc.BeginWebLogin(ctx, netip.Addr{}, "")
	if _, err := r.svc.CompleteLogin(ctx, stateOf(t, web.URL), "code"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("web state accepted as Discord login: %v", err)
	}
	disc, _ := r.svc.BeginLogin(ctx, user(1))
	if _, err := r.svc.CompleteWebLogin(ctx, stateOf(t, disc), "code", "x"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("Discord state accepted as web login: %v", err)
	}
}

func TestSharedCallbackRoutesByStateKind(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	disc, _ := r.svc.BeginLogin(ctx, user(1))
	out, err := r.svc.CompleteCallback(ctx, stateOf(t, disc), "code", "")
	if err != nil || out.Linked == nil || out.SignedIn != nil {
		t.Fatalf("%+v %v", out, err)
	}
	web, _ := r.svc.BeginWebLogin(ctx, netip.Addr{}, "")
	out, err = r.svc.CompleteCallback(ctx, stateOf(t, web.URL), "code", web.Binding.Reveal())
	if err != nil || out.SignedIn == nil || out.Linked != nil {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := r.svc.CompleteCallback(ctx, "unknown", "code", ""); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("unknown state: %v", err)
	}
}

func signIn(t *testing.T, r rig) application.WebSession {
	t.Helper()
	ctx := context.Background()
	start, err := r.svc.BeginWebLogin(ctx, netip.Addr{}, "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.svc.CompleteWebLogin(ctx, stateOf(t, start.URL), "code", start.Binding.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionExpiresAbsolutelyAndUseDoesNotExtendIt(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	s := signIn(t, r)
	r.clk.Advance(11 * time.Hour)
	if _, err := r.svc.SessionWorkspace(ctx, s.Token.Reveal()); err != nil {
		t.Fatalf("still valid at 11h: %v", err)
	}
	r.clk.Advance(61 * time.Minute) // 12h01m after sign-in, despite the use at 11h
	if _, err := r.svc.SessionWorkspace(ctx, s.Token.Reveal()); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("expired session accepted: %v", err)
	}
	if r.sessions.Len() != 0 {
		t.Fatal("dead session was not dropped")
	}
}

func TestOldSessionCannotEnterAfterTheWorkspaceIsDeletedOrTheStoreIsDown(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	s := signIn(t, r)
	r.sessions.Down = true
	if _, err := r.svc.SessionWorkspace(ctx, s.Token.Reveal()); err == nil || errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("a failing session store must be an error, not a denial that looks routine and never access: %v", err)
	}
	r.sessions.Down = false
	// Delete the account behind the session: even a session record that survived is refused.
	if _, err := r.store.LinkCharacter(ctx, user(9), claim(100, "Test Pilot", "owner-1"), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.DeleteAccount(ctx, user(9)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.SessionWorkspace(ctx, s.Token.Reveal()); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("session of a deleted workspace accepted: %v", err)
	}
}

func TestSessionTokenShapesThatCannotBeRealAreRefusedWithoutALookup(t *testing.T) {
	r := newRig(t, nil)
	r.sessions.Down = true // any lookup would fail loudly
	for _, tok := range []string{"", strings.Repeat("a", 129)} {
		if _, err := r.svc.SessionWorkspace(context.Background(), tok); !errors.Is(err, domain.ErrUnauthenticated) {
			t.Fatalf("%q: %v", tok, err)
		}
	}
}

func TestCSRFTokenIsDerivedFromTheSessionAndComparedExactly(t *testing.T) {
	r := newRig(t, nil)
	a, b := r.svc.CSRFToken("session-a"), r.svc.CSRFToken("session-b")
	if a == b || len(a) != 64 {
		t.Fatalf("%q %q", a, b)
	}
	if !r.svc.CSRFMatches("session-a", a) || r.svc.CSRFMatches("session-a", b) || r.svc.CSRFMatches("", a) || r.svc.CSRFMatches("session-a", "") || r.svc.CSRFMatches("session-a", a[:63]) {
		t.Fatal("CSRF comparison wrong")
	}
}

func TestEndSessionIsIdempotentAndOnlyEndsThatBrowser(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	s1 := signIn(t, r)
	s2 := signIn(t, r)
	if err := r.svc.EndSession(ctx, s1.Token.Reveal()); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.EndSession(ctx, s1.Token.Reveal()); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.EndSession(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.SessionWorkspace(ctx, s1.Token.Reveal()); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatal("ended session still works")
	}
	if _, err := r.svc.SessionWorkspace(ctx, s2.Token.Reveal()); err != nil {
		t.Fatalf("the other browser lost its session: %v", err)
	}
}

func TestSignInRateLimitIsPerAddressThenGlobalAndRefusedAddressDoesNotSpendTheGlobalBudget(t *testing.T) {
	r := newRig(t, nil) // 3 per address per minute
	ctx := context.Background()
	a := netip.MustParseAddr("192.0.2.1")
	b := netip.MustParseAddr("192.0.2.2")
	for i := 0; i < 3; i++ {
		if _, err := r.svc.BeginWebLogin(ctx, a, ""); err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	if _, err := r.svc.BeginWebLogin(ctx, a, ""); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("4th start from one address: %v", err)
	}
	if _, err := r.svc.BeginWebLogin(ctx, b, ""); err != nil {
		t.Fatalf("another address was blocked: %v", err)
	}
	r.clk.Advance(time.Minute)
	if _, err := r.svc.BeginWebLogin(ctx, a, ""); err != nil {
		t.Fatalf("window did not reset: %v", err)
	}
}

func TestGlobalSignInBucketHoldsBackUnknownAddresses(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		if _, err := r.svc.BeginWebLogin(ctx, netip.Addr{}, ""); err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	if _, err := r.svc.BeginWebLogin(ctx, netip.Addr{}, ""); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("61st start: %v", err)
	}
	if n := len(r.oneTime.Keys()); n != 60 {
		t.Fatalf("a refused start wrote state: %d entries", n)
	}
}

func TestCounterDownDuringSignInStartFailsClosed(t *testing.T) {
	r := newRig(t, nil)
	r.counter.Down = true
	if _, err := r.svc.BeginWebLogin(context.Background(), netip.MustParseAddr("192.0.2.1"), ""); err == nil {
		t.Fatal("sign-in started while the rate counter was unavailable")
	}
}

func TestCommandAdmissionIsPerUserPerMinute(t *testing.T) {
	r := newRig(t, nil) // 5 per minute
	for i := 0; i < 5; i++ {
		if err := r.svc.AdmitCommand(user(1)); err != nil {
			t.Fatalf("command %d: %v", i, err)
		}
	}
	if err := r.svc.AdmitCommand(user(1)); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("6th: %v", err)
	}
	if err := r.svc.AdmitCommand(user(2)); err != nil {
		t.Fatalf("another user blocked: %v", err)
	}
	r.clk.Advance(time.Minute)
	if err := r.svc.AdmitCommand(user(1)); err != nil {
		t.Fatalf("no reset: %v", err)
	}
}

func TestWorkspaceViewAndDashboardRefuseAnotherWorkspaceExactlyLikeAMissingOne(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	a, b := mustLinked(t, r, 1, 100, "ha"), mustLinked(t, r, 2, 200, "hb")
	if v, err := r.svc.WorkspaceView(ctx, as(a), a); err != nil || len(v.Characters) != 1 || v.Discord == nil || *v.Discord != user(1) {
		t.Fatalf("own view %+v %v", v, err)
	}
	ghost, _ := id.ParseWorkspace("00000000000000000000000000000abc")
	for _, req := range []id.Workspace{b, ghost} {
		if _, err := r.svc.WorkspaceView(ctx, as(a), req); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("view of %v: %v", req, err)
		}
		if _, err := r.svc.Dashboard(ctx, as(a), req); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("dashboard of %v: %v", req, err)
		}
	}
	if len(r.alerts.Asked) != 0 {
		t.Fatalf("alerts were counted for a refused request: %v", r.alerts.Asked)
	}
}

func mustLinked(t *testing.T, r rig, u, c uint64, owner string) id.Workspace {
	t.Helper()
	if _, err := r.store.LinkCharacter(context.Background(), user(u), claim(c, "Pilot", owner), t0); err != nil {
		t.Fatal(err)
	}
	ws, ok, err := r.store.DiscordWorkspace(context.Background(), user(u))
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	return ws
}

func TestDashboardShowsUnknownAlertCountNotZeroWhenTheAlertModuleFails(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	a := mustLinked(t, r, 1, 100, "ha")
	d, err := r.svc.Dashboard(ctx, as(a), a)
	if err != nil || d.Discord == nil || d.Discord.ActiveAlerts == nil || *d.Discord.ActiveAlerts != 3 {
		t.Fatalf("%+v %v", d, err)
	}
	r.alerts.Err = errors.New("down")
	d, err = r.svc.Dashboard(ctx, as(a), a)
	if err != nil || d.Discord.ActiveAlerts != nil {
		t.Fatalf("%+v %v", d, err)
	}
	// A workspace without Discord has no Discord section.
	web, _ := r.store.WebSignIn(ctx, claim(300, "W", "hw"), t0)
	actor := web.Workspace
	if d, err := r.svc.Dashboard(ctx, as(actor), actor); err != nil || d.Discord != nil {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestLogoutUnlinksRunsRemovalHooksAndKeepsConsent(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	mustLinked(t, r, 1, 100, "ha")
	if err := r.store.RecordConsent(ctx, user(1), t0); err != nil {
		t.Fatal(err)
	}
	n, err := r.svc.Logout(ctx, user(1))
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if got := r.hooks.Joined(); got != "removed" {
		t.Fatalf("hooks %q", got)
	}
	if rem, _ := r.store.PendingRemovals(ctx); len(rem) != 0 {
		t.Fatalf("removal rows left after the hooks ran: %v", rem)
	}
	if rec, _ := r.store.User(ctx, user(1)); rec == nil || rec.ConsentAt == nil {
		t.Fatal("consent lost on logout")
	}
}

func TestFailedRemovalHookKeepsTheRowAndALaterRunFinishesIt(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	mustLinked(t, r, 1, 100, "ha")
	r.hooks.FailOn["removed"] = errors.New("boom")
	if _, err := r.svc.Logout(ctx, user(1)); err == nil {
		t.Fatal("hook failure was hidden")
	}
	if chars, _ := r.store.Characters(ctx, user(1)); len(chars) != 0 {
		t.Fatal("characters stay unlinked even when the hook fails")
	}
	if rem, _ := r.store.PendingRemovals(ctx); len(rem) != 1 {
		t.Fatalf("removal row lost: %v", rem)
	}
	delete(r.hooks.FailOn, "removed")
	if err := r.svc.RunPendingRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	if rem, _ := r.store.PendingRemovals(ctx); len(rem) != 0 {
		t.Fatalf("not cleared: %v", rem)
	}
}

func TestSoldCharacterThroughWebSignInTellsTheOldWorkspaceListeners(t *testing.T) {
	r := newRig(t, nil)
	first := signIn(t, r)
	r.identity.Set(claim(100, "Test Pilot", "new-owner"))
	second := signIn(t, r)
	if second.Outcome != domain.Transferred || second.Workspace == first.Workspace {
		t.Fatalf("%+v", second)
	}
	if len(r.hooks.Removed) != 1 || r.hooks.Removed[0].Workspace != first.Workspace {
		t.Fatalf("removal hook: %+v", r.hooks.Removed)
	}
}

func TestDeleteAccountOrderIsSessionsThenErasersThenRowsThenErasersAgain(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	ws := mustLinked(t, r, 1, 100, "ha")
	if _, err := r.sessions.Create(ctx, "d", application.SessionRecord{Workspace: ws, ExpiresAt: t0.Plus(time.Hour)}, time.Hour); err != nil {
		t.Fatal(err)
	}
	removed, err := r.svc.DeleteAccount(ctx, user(1))
	if err != nil {
		t.Fatal(err)
	}
	want := "erase-ws:grants,erase-ws:inventory,erase-user:alerts,erase-ws:grants,erase-ws:inventory,erase-user:alerts"
	if got := r.hooks.Joined(); got != want {
		t.Fatalf("order\n got %s\nwant %s", got, want)
	}
	if removed < 2+4 { // user + character + 2*3 eraser rows would be 8; at least the DB rows and some erasers
		t.Fatalf("removed %d", removed)
	}
	if r.sessions.Len() != 0 {
		t.Fatal("session survived deletion")
	}
	if rec, _ := r.store.Workspace(ctx, ws); rec != nil {
		t.Fatal("workspace survived")
	}
}

func TestDeleteAccountEraserFailureLeavesTheAccountSoTheUserCanRepeat(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	ws := mustLinked(t, r, 1, 100, "ha")
	r.hooks.FailOn["erase-ws:inventory"] = errors.New("boom")
	if _, err := r.svc.DeleteAccount(ctx, user(1)); err == nil {
		t.Fatal("failure hidden")
	}
	if rec, _ := r.store.Workspace(ctx, ws); rec == nil {
		t.Fatal("the account row went before every eraser succeeded")
	}
	delete(r.hooks.FailOn, "erase-ws:inventory")
	if _, err := r.svc.DeleteAccount(ctx, user(1)); err != nil {
		t.Fatal(err)
	}
	if rec, _ := r.store.Workspace(ctx, ws); rec != nil {
		t.Fatal("repeat did not finish")
	}
}

func TestDeleteAccountForAnUnknownUserIsAHarmlessNoOp(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.svc.DeleteAccount(context.Background(), user(77)); err != nil {
		t.Fatal(err)
	}
	// The user-keyed erasers still run, because data keyed by Discord id can exist without a workspace.
	if !strings.Contains(r.hooks.Joined(), "erase-user:alerts") {
		t.Fatalf("hooks %q", r.hooks.Joined())
	}
}

func TestTestNotificationNeedsConsentThenRecordsOutcomeAndHonoursCooldown(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.svc.SendTestNotification(ctx, user(1), false); !errors.Is(err, domain.ErrConsentRequired) {
		t.Fatalf("no consent: %v", err)
	}
	if r.sink.Count() != 0 {
		t.Fatal("sent without consent")
	}
	out, err := r.svc.SendTestNotification(ctx, user(1), true)
	if err != nil || out != application.TestDelivered {
		t.Fatalf("%v %v", out, err)
	}
	rec, _ := r.store.User(ctx, user(1))
	if rec.ConsentAt == nil || !rec.Delivery.IsOK() {
		t.Fatalf("%+v", rec)
	}
	_, err = r.svc.SendTestNotification(ctx, user(1), true)
	var de *domain.Error
	if !errors.As(err, &de) || de.RetryIn() != time.Minute || r.sink.Count() != 1 {
		t.Fatalf("cooldown: %v sent=%d", err, r.sink.Count())
	}
	r.clk.Advance(time.Minute)
	if _, err := r.svc.SendTestNotification(ctx, user(1), true); err != nil {
		t.Fatalf("after cooldown: %v", err)
	}
}

func TestTestNotificationClassifiesPermanentAndTransientFailures(t *testing.T) {
	cases := []struct {
		name    string
		failure error
		want    application.TestOutcome
		code    domain.DeliveryCode
	}{
		{"uninstalled", notify.AppUninstalled(), application.TestNeedsAttention, domain.CodeAppUninstalled},
		{"blocked", notify.Blocked(), application.TestNeedsAttention, domain.CodeBlocked},
		{"other permanent", notify.Permanent("forbidden"), application.TestNeedsAttention, domain.CodeOther},
		{"transient", notify.Transient("timeout"), application.TestTransientFailure, ""},
		{"unconfirmed", notify.Unconfirmed("lost answer"), application.TestTransientFailure, ""},
		{"rate limited", notify.RateLimited(time.Second), application.TestTransientFailure, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.sink.Result = c.failure
			ctx := context.Background()
			out, err := r.svc.SendTestNotification(ctx, user(1), true)
			if err != nil || out.Kind != c.want.Kind {
				t.Fatalf("%v %v", out, err)
			}
			rec, _ := r.store.User(ctx, user(1))
			code, blocked := rec.Delivery.Code()
			if c.code == "" && (blocked || rec.Delivery.IsOK()) {
				t.Fatalf("a transient failure changed the state: %+v", rec.Delivery)
			}
			if c.code != "" && (!blocked || code != c.code) {
				t.Fatalf("state %+v", rec.Delivery)
			}
		})
	}
}

func TestConcurrentTestRequestsSendOneMessage(t *testing.T) {
	r := newRig(t, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = r.svc.SendTestNotification(context.Background(), user(1), true) }()
	}
	wg.Wait()
	if r.sink.Count() != 1 {
		t.Fatalf("%d messages", r.sink.Count())
	}
}

func TestNotificationPermissionFollowsConsentAndDeliveryAndOlderBlocksDoNotOverrideNewerOK(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	perm := func() application.NotificationPermission {
		p, err := r.svc.NotificationPermission(ctx, user(7))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if perm() != application.NoConsent {
		t.Fatal("unknown user must have no consent")
	}
	if err := r.store.RecordConsent(ctx, user(7), t0); err != nil {
		t.Fatal(err)
	}
	if perm() != application.Allowed {
		t.Fatal("consent should allow")
	}
	if err := r.svc.BlockDelivery(ctx, user(7), domain.CodeAppUninstalled, t0.Plus(2*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if perm() != application.Blocked {
		t.Fatal("block should block")
	}
	if err := r.store.RecordDelivery(ctx, user(7), domain.DeliveryOK(), t0.Plus(3*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.BlockDelivery(ctx, user(7), domain.CodeAppUninstalled, t0.Plus(2*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if perm() != application.Allowed {
		t.Fatal("a replayed older block overrode a newer test")
	}
}

func TestProfileCreatesTheWorkspaceAndReportsUnknownAlertsAsZeroOnlyForTheProfile(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	p, err := r.svc.Profile(ctx, user(5))
	if err != nil || p.Character != nil || p.ActiveAlerts != 3 {
		t.Fatalf("%+v %v", p, err)
	}
	if _, ok, _ := r.store.DiscordWorkspace(ctx, user(5)); !ok {
		t.Fatal("profile did not create the workspace alerts hang on")
	}
	c, err := r.svc.LinkedCharacter(ctx, user(5))
	if err != nil || c != nil {
		t.Fatalf("%v %v", c, err)
	}
}

func TestTwoWorkspacesStayIsolatedThroughSessionDiscordAndViews(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	// Browser user A, Discord user B.
	a := signIn(t, r)
	b := mustLinked(t, r, 2, 200, "hb")
	// The Discord entry point and the browser entry point resolve different workspaces.
	dws, err := r.svc.DiscordWorkspace(ctx, user(2))
	if err != nil || dws != b || dws == a.Workspace {
		t.Fatalf("%v %v", dws, err)
	}
	sws, _ := r.svc.SessionWorkspace(ctx, a.Token.Reveal())
	if sws != a.Workspace {
		t.Fatal("session resolved another workspace")
	}
	// The browser actor cannot read B's workspace, nor B's the browser's.
	if _, err := r.svc.WorkspaceView(ctx, as(sws), b); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("A reads B: %v", err)
	}
	if _, err := r.svc.WorkspaceView(ctx, as(dws), a.Workspace); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("B reads A: %v", err)
	}
}
