package web_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// These tests close G08 coverage rows of the Rust callback tests (modules/accounts/src/http/mod.rs)
// that TestCallbackErrorsAreHTMLWithSecurityHeadersAndEscapedAndHideDetails does not pin.

func TestAMissingCodeIs400AndBurnsTheState(t *testing.T) {
	r := newRig(t, web.Modules{})
	state := stateFromNew(t, r)
	if res := r.do("GET", "/auth/callback?state="+state, nil); res.Code != 400 {
		t.Fatalf("missing code answered %d", res.Code)
	}
	if res := r.do("GET", "/auth/callback?code=c&state="+state, nil); res.Code != 400 {
		t.Fatalf("the state survived a callback without a code: %d", res.Code)
	}
	if r.identity.Calls() != 0 {
		t.Fatal("EVE was called for a state that had no code")
	}
}

func TestAReplayedCallbackIs400(t *testing.T) {
	r := newRig(t, web.Modules{})
	state := stateFromNew(t, r)
	if res := r.do("GET", "/auth/callback?code=c&state="+state, nil); res.Code != 200 {
		t.Fatalf("first use answered %d %s", res.Code, res.Body)
	}
	if res := r.do("GET", "/auth/callback?code=c&state="+state, nil); res.Code != 400 {
		t.Fatalf("replay answered %d", res.Code)
	}
}

func TestIdentityFailuresMapToAStatusAndHideTheDetails(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
	}{
		"transient":   {domain.Identity(fault.TransientInfra), 502},
		"protocol":    {domain.Identity(fault.UpstreamProtocol), 502},
		"auth":        {domain.Identity(fault.Authentication), 400},
		"other owner": {domain.ErrCharacterOwnedByAnotherUser, 409},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, web.Modules{})
			r.identity.Err = c.err
			res := r.do("GET", "/auth/callback?code=c&state="+stateFromNew(t, r), nil)
			if res.Code != c.status {
				t.Fatalf("status %d want %d: %s", res.Code, c.status, res.Body)
			}
			body := res.Body.String()
			for _, leak := range []string{"identity provider failed", "transient", "protocol", "storage"} {
				if strings.Contains(strings.ToLower(body), leak) {
					t.Errorf("the page leaks %q: %s", leak, body)
				}
			}
			if !strings.Contains(body, "Login failed") {
				t.Errorf("the page does not say that the login failed: %s", body)
			}
		})
	}
}

func TestTheResponseNeverContainsTheCodeTheStateOrASecret(t *testing.T) {
	r := newRig(t, web.Modules{})
	state := stateFromNew(t, r)
	ok := r.do("GET", "/auth/callback?code=CODE-VALUE-123&state="+state, nil).Body.String()
	bad := r.do("GET", "/auth/callback?code=CODE-VALUE-123&state=STATE-VALUE-456", nil).Body.String()
	for _, body := range []string{ok, bad} {
		for _, secret := range []string{"CODE-VALUE-123", "STATE-VALUE-456", state} {
			if strings.Contains(body, secret) {
				t.Errorf("the page contains %q: %s", secret, body)
			}
		}
	}
}

func TestTheCallbackPathFollowsTheConfiguredPath(t *testing.T) {
	r := newRigAt(t, web.Modules{}, "/custom/return")
	if res := r.do("GET", "/custom/return?code=c&state=x", nil); res.Code != 400 {
		t.Fatalf("the configured path answered %d", res.Code)
	}
	if res := r.do("GET", "/auth/callback?code=c&state=x", nil); res.Code != 404 {
		t.Fatalf("the default path answered %d although another one is configured", res.Code)
	}
}

// start makes one sign-in start from peer with an optional X-Forwarded-For header.
func (r rig) start(peer, forwarded string) int {
	req := httptest.NewRequest("GET", "/api/v1/session/login", nil)
	req.RemoteAddr = peer
	if forwarded != "" {
		req.Header.Set("X-Forwarded-For", forwarded)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec.Code
}

func TestAForwardedHeaderIsNotBelievedUnlessThePeerIsATrustedProxy(t *testing.T) {
	r := newRig(t, web.Modules{})
	// One peer that is not a trusted proxy cannot pick a new budget with a header of its own.
	var last int
	for i := 0; i < 25; i++ {
		last = r.start("203.0.113.9:1000", fmt.Sprintf("198.51.100.%d", i+1))
	}
	if last != 429 {
		t.Fatalf("a client-chosen header gave the 25th start a fresh budget: %d", last)
	}
}

func TestBehindATrustedProxyEachClientHasItsOwnBudget(t *testing.T) {
	r := newRigWith(t, web.Modules{}, func(s *web.Settings) { s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")} })
	var last int
	for i := 0; i < 25; i++ {
		last = r.start("10.0.0.1:1000", "198.51.100.1")
	}
	if last != 429 {
		t.Fatalf("one client behind the proxy was not limited: %d", last)
	}
	if got := r.start("10.0.0.1:1000", "198.51.100.2"); got != 303 {
		t.Fatalf("another client behind the same proxy shares the budget: %d", got)
	}
}

func TestARequestWithoutAKnownPeerIsNotLimitedPerAddress(t *testing.T) {
	r := newRig(t, web.Modules{})
	for i := 0; i < 25; i++ {
		if got := r.start("not-an-address", ""); got != 303 {
			t.Fatalf("start %d without a peer answered %d", i+1, got)
		}
	}
}

func TestTheSessionCookieIsFoundAmongSeveralCookies(t *testing.T) {
	r := newRig(t, web.Modules{})
	session, _ := r.signIn(t)
	res := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "theme=dark; __Host-eve_session=" + session + "; other=1"})
	if res.Code != 200 {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
}

func TestOverPlainHTTPForDevelopmentTheCookiesDropSecureAndTheHostPrefix(t *testing.T) {
	r := newRigWith(t, web.Modules{}, func(s *web.Settings) { s.Secure = false })
	res := r.do("GET", "/api/v1/session/login", nil)
	cookie := res.Header().Get("Set-Cookie")
	if !strings.HasPrefix(cookie, "eve_login=") || strings.Contains(cookie, "Secure") || strings.Contains(cookie, "__Host-") {
		t.Fatalf("development cookie: %q", cookie)
	}
	https := newRig(t, web.Modules{}).do("GET", "/api/v1/session/login", nil).Header().Get("Set-Cookie")
	if !strings.HasPrefix(https, "__Host-eve_login=") || !strings.Contains(https, "Secure") {
		t.Fatalf("https cookie: %q", https)
	}
}

// linkDiscord attaches a Discord user to the workspace of the signed-in character.
func (r rig) linkDiscord(t *testing.T, user uint64) {
	t.Helper()
	login, err := r.svc.BeginLogin(context.Background(), id.NewDiscordUser(user))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.CompleteLogin(context.Background(), stateFrom(t, login), "code"); err != nil {
		t.Fatal(err)
	}
}

func TestMeAndTheDashboardReportTheDiscordSideWithoutItsID(t *testing.T) {
	r := newRig(t, web.Modules{})
	session, _ := r.signIn(t)
	cookie := map[string]string{"Cookie": "__Host-eve_session=" + session}
	if res := r.do("GET", "/api/v1/dashboard", cookie); strings.TrimSpace(res.Body.String()) != `{"discord":null}` {
		t.Fatalf("before linking: %s", res.Body)
	}
	r.linkDiscord(t, 987654321)
	me := r.do("GET", "/api/v1/me", cookie)
	if !strings.Contains(me.Body.String(), `"discord_connected":true`) || strings.Contains(me.Body.String(), "987654321") {
		t.Fatalf("me: %s", me.Body)
	}
	before := r.do("GET", "/api/v1/dashboard", cookie).Body.String()
	for _, want := range []string{`"consent_at_unix_ms":null`, `"delivery":"unknown"`, `"delivery_reason":null`, `"active_alerts":0`} {
		if !strings.Contains(before, want) {
			t.Errorf("dashboard before consent lacks %s: %s", want, before)
		}
	}
	if _, err := r.svc.SendTestNotification(context.Background(), id.NewDiscordUser(987654321), true); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.BlockDelivery(context.Background(), id.NewDiscordUser(987654321), domain.CodeBlocked, clock.Millis(1_800_000_000_500)); err != nil {
		t.Fatal(err)
	}
	r.alerts.Count = 4
	after := r.do("GET", "/api/v1/dashboard", cookie).Body.String()
	for _, want := range []string{`"delivery":"needs_attention"`, `"delivery_reason":"blocked"`, `"active_alerts":4`, `"consent_at_unix_ms":"`} {
		if !strings.Contains(after, want) {
			t.Errorf("dashboard after blocking lacks %s: %s", want, after)
		}
	}
	if strings.Contains(after, "987654321") {
		t.Errorf("the dashboard shows the Discord id: %s", after)
	}
	r.alerts.Err = errors.New("alerts are down")
	if down := r.do("GET", "/api/v1/dashboard", cookie).Body.String(); !strings.Contains(down, `"active_alerts":null`) {
		t.Errorf("an unreadable alert count must be unknown, not zero: %s", down)
	}
}

func TestADiscordLoginStillLinksWhenWebIsEnabledAndAStaleLoginCookieIsSent(t *testing.T) {
	r := newRig(t, web.Modules{})
	state := stateFromNew(t, r)
	res := r.do("GET", "/auth/callback?code=c&state="+state, map[string]string{"Cookie": "__Host-eve_login=stale-cookie"})
	if res.Code != 200 || !strings.Contains(res.Body.String(), "linked") || res.cookie("__Host-eve_session") != "" {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
}

func TestTheDashboardNeedsASessionAndIsNeverCached(t *testing.T) {
	r := newRig(t, web.Modules{})
	res := r.do("GET", "/api/v1/dashboard", nil)
	if res.Code != 401 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("without a session: %d %v", res.Code, res.Header())
	}
	session, _ := r.signIn(t)
	res = r.do("GET", "/api/v1/dashboard", map[string]string{"Cookie": "__Host-eve_session=" + session})
	if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("with a session: %d %v", res.Code, res.Header())
	}
}
