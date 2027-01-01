package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application/fakes"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const origin = "https://app.example.test"

type rig struct {
	h        http.Handler
	svc      *application.Service
	identity *fakes.Identity
	sessions *fakes.Sessions
	clk      *clock.Manual
	grants   *fakeGrants
	alerts   *fakes.Alerts
}

type fakeGrants struct {
	owns    string
	session string
	state   string
	code    string
	err     error
	called  int
}

func (g *fakeGrants) OwnsState(s string) bool { return strings.HasPrefix(s, "g1.") }
func (g *fakeGrants) Finish(_ context.Context, session, state, code string) (string, error) {
	g.called++
	g.session, g.state, g.code = session, state, code
	return "Not allowed here.", g.err
}

func newRig(t *testing.T, mods web.Modules) rig { return newRigAt(t, mods, "/auth/callback") }

func newRigAt(t *testing.T, mods web.Modules, callbackPath string) rig {
	return newRigWith(t, mods, func(s *web.Settings) { s.CallbackPath = callbackPath })
}

// newRigWith builds the rig and lets a test change the handler settings first.
func newRigWith(t *testing.T, mods web.Modules, mutate func(*web.Settings)) rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := rig{identity: fakes.NewIdentity(domain.IdentityClaim{Character: id.NewCharacter(5), Name: "Test Pilot", OwnerHash: "owner-5"}),
		sessions: fakes.NewSessions(), clk: clock.NewManual(1_800_000_000_000), grants: &fakeGrants{}, alerts: &fakes.Alerts{}}
	r.identity.URLBase = "https://login.example.test/authorize"
	r.svc = application.New(application.Deps{Store: pgstore.New(pool, id.Random{}), OneTime: fakes.NewOneTime(), Sessions: r.sessions,
		Counter: fakes.NewCounter(), Identity: r.identity, Secrets: &fakes.Secrets{}, Sink: &fakes.Sink{}, Alerts: r.alerts, Clock: r.clk},
		application.Config{StateTTL: 10 * time.Minute, SessionTTL: 12 * time.Hour, CommandsPerMinute: 30, SignInPerMinute: 20})
	settings := web.Settings{PublicOrigin: origin, Secure: true, CallbackPath: "/auth/callback", Modules: mods}
	if mutate != nil {
		mutate(&settings)
	}
	hd := web.New(r.svc, settings, r.grants)
	mounts := append(hd.Mounts(), httpserver.APIFallback())
	h, err := httpserver.Build(httpserver.Ops{}, mounts...)
	if err != nil {
		t.Fatal(err)
	}
	r.h = h
	return r
}

type resp struct {
	*httptest.ResponseRecorder
}

func (r rig) do(method, target string, hdr map[string]string) resp {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "192.0.2.10:4444"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return resp{rec}
}

func (r resp) cookie(name string) string {
	for _, c := range r.Header().Values("Set-Cookie") {
		if v, ok := strings.CutPrefix(c, name+"="); ok {
			v, _, _ = strings.Cut(v, ";")
			return v
		}
	}
	return ""
}

func stateFrom(t *testing.T, loc string) string {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil || u.Query().Get("state") == "" {
		t.Fatalf("no state in %q", loc)
	}
	return u.Query().Get("state")
}

// startLogin runs the sign-in start and returns the state and the login cookie value.
func (r rig) startLogin(t *testing.T, ret string) (state, binding string) {
	t.Helper()
	target := "/api/v1/session/login"
	if ret != "" {
		target += "?return=" + url.QueryEscape(ret)
	}
	res := r.do("GET", target, nil)
	if res.Code != 303 {
		t.Fatalf("login start %d %s", res.Code, res.Body)
	}
	return stateFrom(t, res.Header().Get("Location")), res.cookie("__Host-eve_login")
}

func (r rig) signIn(t *testing.T) (session, csrf string) {
	t.Helper()
	state, binding := r.startLogin(t, "")
	res := r.do("GET", "/auth/callback?code=c&state="+state, map[string]string{"Cookie": "__Host-eve_login=" + binding})
	if res.Code != 303 {
		t.Fatalf("callback %d %s", res.Code, res.Body)
	}
	session = res.cookie("__Host-eve_session")
	me := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + session})
	var body struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(me.Body.Bytes(), &body); err != nil || body.CSRF == "" {
		t.Fatalf("me %d %s", me.Code, me.Body)
	}
	return session, body.CSRF
}

var placeholder = regexp.MustCompile(`^<[a-z_]+>$`)

// match compares an expected JSON value with an actual one; a "<name>" string matches any non-empty string.
func match(t *testing.T, path string, want, got any) {
	t.Helper()
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || len(g) != len(w) {
			t.Errorf("%s: want object %v got %v", path, w, got)
			return
		}
		for k, v := range w {
			match(t, path+"."+k, v, g[k])
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			t.Errorf("%s: want array %v got %v", path, w, got)
			return
		}
		for i := range w {
			match(t, path+"[]", w[i], g[i])
		}
	case string:
		g, ok := got.(string)
		if !ok || (placeholder.MatchString(w) && g == "") || (!placeholder.MatchString(w) && g != w) {
			t.Errorf("%s: want %q got %v", path, w, got)
		}
	default:
		if want != got {
			t.Errorf("%s: want %v got %v", path, want, got)
		}
	}
}

// TestSessionContractCases replays contracts/cases/http/session.json, the examples the Rust runner
// also executes, against the Go routes.
func TestSessionContractCases(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../contracts/cases/http/session.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Examples []struct {
			Name    string `json:"name"`
			As      string `json:"as"`
			Cookie  string `json:"cookie"`
			Request struct {
				Method, Path, CSRF string
			} `json:"request"`
			Response struct {
				Status    int               `json:"status"`
				Headers   map[string]string `json:"headers"`
				Body      any               `json:"body"`
				SetCookie *[]string         `json:"set_cookie"`
			} `json:"response"`
		} `json:"examples"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	cookieShape := regexp.MustCompile(`^([^=;]+)=[A-Za-z0-9_-]+;`)
	for _, ex := range file.Examples {
		t.Run(ex.Name, func(t *testing.T) {
			r := newRig(t, web.Modules{Inventory: true, Today: true})
			hdr := map[string]string{}
			path := ex.Request.Path
			var csrf, session string
			switch ex.As {
			case "signed_in":
				session, csrf = r.signIn(t)
				hdr["Cookie"] = "__Host-eve_session=" + session
			case "login_started":
				state, binding := r.startLogin(t, "/app/today")
				path = strings.ReplaceAll(path, "<state>", state)
				hdr["Cookie"] = "__Host-eve_login=" + binding
			}
			if ex.Cookie != "" {
				hdr["Cookie"] = ex.Cookie
			}
			if ex.Request.Method == "POST" {
				hdr["Origin"] = origin
				switch ex.Request.CSRF {
				case "missing":
				case "wrong":
					hdr["X-CSRF-Token"] = strings.Repeat("0", 64)
				default:
					hdr["X-CSRF-Token"] = csrf
				}
			}
			res := r.do(ex.Request.Method, path, hdr)
			if res.Code != ex.Response.Status {
				t.Fatalf("status %d want %d: %s", res.Code, ex.Response.Status, res.Body)
			}
			for k, want := range ex.Response.Headers {
				got := res.Header().Get(k)
				if k == "location" && strings.Contains(want, "<state>") {
					// The fake identity builds its own challenge; the contract only fixes the shape.
					if !strings.HasPrefix(got, "https://login.example.test/authorize?state=") || !strings.Contains(got, "&code_challenge=") {
						t.Errorf("location %q", got)
					}
					continue
				}
				if got != want {
					t.Errorf("header %s = %q want %q", k, got, want)
				}
			}
			if ex.Response.Body != nil {
				var body any
				if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
					t.Fatalf("body not JSON: %s", res.Body)
				}
				match(t, "body", ex.Response.Body, body)
			}
			if ex.Response.SetCookie != nil {
				got := res.Header().Values("Set-Cookie")
				if len(got) != len(*ex.Response.SetCookie) {
					t.Fatalf("cookies %v want %v", got, *ex.Response.SetCookie)
				}
				for i, want := range *ex.Response.SetCookie {
					g := got[i]
					if strings.Contains(want, "=<token>;") {
						g = cookieShape.ReplaceAllString(g, "$1=<token>;")
					}
					if g != want {
						t.Errorf("cookie %d = %q want %q", i, g, want)
					}
				}
			}
		})
	}
}

func TestCallbackWithoutTheBrowsersLoginCookieIsRefusedAndTheStateIsBurned(t *testing.T) {
	r := newRig(t, web.Modules{})
	state, binding := r.startLogin(t, "")
	res := r.do("GET", "/auth/callback?code=c&state="+state, nil) // a different browser
	if res.Code != 400 || res.cookie("__Host-eve_session") != "" {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
	if r.identity.Calls() != 0 {
		t.Fatal("EVE reached for a callback from another browser")
	}
	res = r.do("GET", "/auth/callback?code=c&state="+state, map[string]string{"Cookie": "__Host-eve_login=" + binding})
	if res.Code != 400 {
		t.Fatalf("burned state accepted: %d", res.Code)
	}
}

func TestCallbackErrorsAreHTMLWithSecurityHeadersAndEscapedAndHideDetails(t *testing.T) {
	r := newRig(t, web.Modules{})
	r.identity.Claim.Name = `<script>alert(1)</script>`
	disc, _ := r.svc.BeginLogin(context.Background(), id.NewDiscordUser(9))
	res := r.do("GET", "/auth/callback?code=c&state="+stateFrom(t, disc), nil)
	body := res.Body.String()
	if res.Code != 200 || strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("name not escaped: %d %s", res.Code, body)
	}
	for k, v := range map[string]string{"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer"} {
		if res.Header().Get(k) != v {
			t.Errorf("%s = %q", k, res.Header().Get(k))
		}
	}
	for _, target := range []string{"/auth/callback", "/auth/callback?state=unknown&code=c", "/auth/callback?state=" + strings.Repeat("x", 200) + "&code=c"} {
		res := r.do("GET", target, nil)
		if res.Code != 400 {
			t.Errorf("%s: %d", target, res.Code)
		}
	}
	denied := r.do("GET", "/auth/callback?error=access_denied&state="+stateFromNew(t, r), nil)
	if denied.Code != 400 || !strings.Contains(denied.Body.String(), "cancelled") {
		t.Fatalf("%d %s", denied.Code, denied.Body)
	}
}

func stateFromNew(t *testing.T, r rig) string {
	t.Helper()
	u, err := r.svc.BeginLogin(context.Background(), id.NewDiscordUser(8))
	if err != nil {
		t.Fatal(err)
	}
	return stateFrom(t, u)
}

func TestReturnTargetsOutsideTheAppAreIgnored(t *testing.T) {
	r := newRig(t, web.Modules{})
	for _, bad := range []string{"https://evil.example/", "//evil.example", "/other", "/app/../x", "/app\\evil", "/app/a%2f", "/app?x=1"} {
		state, binding := r.startLogin(t, bad)
		res := r.do("GET", "/auth/callback?code=c&state="+state, map[string]string{"Cookie": "__Host-eve_login=" + binding})
		if res.Code != 303 || res.Header().Get("Location") != "/app/" {
			t.Errorf("%q -> %d %q", bad, res.Code, res.Header().Get("Location"))
		}
	}
}

func TestSignInRateLimitAnswers429FromTheSameAddress(t *testing.T) {
	r := newRig(t, web.Modules{})
	var last int
	for i := 0; i < 25; i++ {
		last = r.do("GET", "/api/v1/session/login", nil).Code
	}
	if last != 429 {
		t.Fatalf("25th start answered %d", last)
	}
}

func TestSessionCookieOfAnotherUsersWorkspaceNeverShowsTheirData(t *testing.T) {
	r := newRig(t, web.Modules{})
	sessionA, _ := r.signIn(t)
	r.identity.Set(domain.IdentityClaim{Character: id.NewCharacter(6), Name: "Other Pilot", OwnerHash: "owner-6"})
	sessionB, _ := r.signIn(t)
	for session, want := range map[string]string{sessionA: "Test Pilot", sessionB: "Other Pilot"} {
		me := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + session})
		if !strings.Contains(me.Body.String(), want) || strings.Count(me.Body.String(), "Pilot") != 1 {
			t.Fatalf("%s: %s", want, me.Body)
		}
	}
}

func TestExpiredSessionAnswers401AndClearsTheCookie(t *testing.T) {
	r := newRig(t, web.Modules{})
	session, _ := r.signIn(t)
	r.clk.Advance(13 * time.Hour)
	res := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + session})
	if res.Code != 401 || !strings.Contains(res.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("%d %v", res.Code, res.Header())
	}
}

func TestSessionStoreOutageIs503AndKeepsTheCookie(t *testing.T) {
	r := newRig(t, web.Modules{})
	session, _ := r.signIn(t)
	r.sessions.Down = true
	res := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + session})
	if res.Code != 503 || res.Header().Get("Set-Cookie") != "" || res.Body.String() != `{"error":"unavailable"}` {
		t.Fatalf("%d %v %s", res.Code, res.Header(), res.Body)
	}
}

func TestLogoutNeedsOriginAndTokenAndOnlyEndsThatSession(t *testing.T) {
	r := newRig(t, web.Modules{})
	s1, csrf1 := r.signIn(t)
	s2, _ := r.signIn(t)
	cookie := map[string]string{"Cookie": "__Host-eve_session=" + s1, "X-CSRF-Token": csrf1}
	if res := r.do("POST", "/api/v1/session/logout", cookie); res.Code != 403 {
		t.Fatalf("without Origin: %d", res.Code)
	}
	cookie["Origin"] = "https://evil.example"
	if res := r.do("POST", "/api/v1/session/logout", cookie); res.Code != 403 {
		t.Fatalf("foreign Origin: %d", res.Code)
	}
	cookie["Origin"] = origin
	if res := r.do("POST", "/api/v1/session/logout", cookie); res.Code != 204 {
		t.Fatalf("%d", res.Code)
	}
	if res := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + s1}); res.Code != 401 {
		t.Fatalf("logged-out session still works: %d", res.Code)
	}
	if res := r.do("GET", "/api/v1/me", map[string]string{"Cookie": "__Host-eve_session=" + s2}); res.Code != 200 {
		t.Fatalf("other session lost: %d", res.Code)
	}
}

func TestAuthenticatorForOtherModulesChecksOriginCSRFAndSession(t *testing.T) {
	r := newRig(t, web.Modules{})
	hd := web.New(r.svc, web.Settings{PublicOrigin: origin, Secure: true, CallbackPath: "/auth/callback"}, nil)
	session, csrf := r.signIn(t)
	call := func(method string, hdr map[string]string, mutate bool) (int, bool) {
		req := httptest.NewRequest(method, "/x", nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		var ok bool
		if mutate {
			_, ok = hd.Mutate(rec, req)
		} else {
			_, ok = hd.Read(rec, req)
		}
		return rec.Code, ok
	}
	c := "__Host-eve_session=" + session
	if code, ok := call("GET", map[string]string{"Cookie": c}, false); !ok || code != 200 {
		t.Fatalf("read %d %v", code, ok)
	}
	if code, ok := call("GET", nil, false); ok || code != 401 {
		t.Fatalf("anonymous read %d %v", code, ok)
	}
	if code, ok := call("POST", map[string]string{"Cookie": c, "Origin": origin}, true); ok || code != 403 {
		t.Fatalf("mutation without CSRF %d %v", code, ok)
	}
	if code, ok := call("POST", map[string]string{"Cookie": c, "Origin": origin, "X-CSRF-Token": csrf}, true); !ok || code != 200 {
		t.Fatalf("valid mutation %d %v", code, ok)
	}
}

func TestGrantStatesAreHandedToTheGrantsModuleWithTheBrowsersSession(t *testing.T) {
	r := newRig(t, web.Modules{Grants: true})
	res := r.do("GET", "/auth/callback?code=abc&state=g1.xyz", map[string]string{"Cookie": "__Host-eve_session=sess"})
	if res.Code != 303 || res.Header().Get("Location") != "/app/" || r.grants.session != "sess" || r.grants.code != "abc" || r.identity.Calls() != 0 {
		t.Fatalf("%d %v %+v", res.Code, res.Header(), r.grants)
	}
	r.grants.err = web.ErrGrantRejected
	res = r.do("GET", "/auth/callback?error=access_denied&state=g1.xyz", nil)
	if res.Code != 400 || r.grants.code != "" || !strings.Contains(res.Body.String(), "Not allowed here.") {
		t.Fatalf("%d %s code=%q", res.Code, res.Body, r.grants.code)
	}
	r.grants.err = http.ErrAbortHandler
	if res = r.do("GET", "/auth/callback?code=abc&state=g1.xyz", nil); res.Code != 503 {
		t.Fatalf("%d", res.Code)
	}
}

func TestDashboardAnd405sAndUnknownAPIPaths(t *testing.T) {
	r := newRig(t, web.Modules{})
	session, _ := r.signIn(t)
	res := r.do("GET", "/api/v1/dashboard", map[string]string{"Cookie": "__Host-eve_session=" + session})
	if res.Code != 200 || strings.TrimSpace(res.Body.String()) != `{"discord":null}` {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
	if res := r.do("POST", "/api/v1/me", nil); res.Code != 405 {
		t.Fatalf("%d", res.Code)
	}
	if res := r.do("GET", "/api/v1/nope", nil); res.Code != 404 || res.Body.String() != `{"error":"not_found"}` {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
}
