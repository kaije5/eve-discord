package app_test

// End-to-end tests of the composed identity modules: the real application, PostgreSQL and Redis,
// a controlled EVE SSO and a controlled Discord. They show that fresh consent works, that an old
// session cannot enter, and that the same use cases isolate workspaces whether the caller is a
// browser or a Discord user.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

// origin is the configured public origin; only the browser harness changes it.
var origin = "http://localhost:8080"

// fakeDiscord records what the application sends to Discord and answers like it.
type fakeDiscord struct {
	mu     sync.Mutex
	calls  []call
	refuse bool // answer 401 to everything
	srv    *httptest.Server
}

type call struct {
	Method, Path string
	Raw          string
	Body         map[string]any // nil when the body is not a JSON object
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	t.Helper()
	f := &fakeDiscord{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls = append(f.calls, call{r.Method, r.URL.Path, string(raw), body})
		refuse := f.refuse
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case refuse:
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"message":"401: Unauthorized","code":0}`))
		case r.Method == http.MethodPut:
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/users/@me/channels":
			_, _ = w.Write([]byte(`{"id":"900"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"id":"901"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDiscord) sent(method, pathSuffix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method && strings.HasSuffix(c.Path, pathSuffix) {
			out = append(out, c)
		}
	}
	return out
}

type world struct {
	r    *app.Running
	sso  *ssotest.Server
	dc   *fakeDiscord
	priv ed25519.PrivateKey
	log  *bytes.Buffer
}

func newWorld(t *testing.T) world {
	t.Helper()
	e := setup(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sso := ssotest.New(t, clock.System{})
	dc := newFakeDiscord(t)
	cfg := e.config(t, "WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(pub), "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, e.logger(), app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	return world{r: r, sso: sso, dc: dc, priv: priv, log: e.log}
}

func (w world) url(path string) string { return "http://" + w.r.Addr().String() + path }

var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 10 * time.Second}

func (w world) do(t *testing.T, method, path string, hdr map[string]string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, w.url(path), nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name && c.MaxAge >= 0 && c.Value != "" {
			return c
		}
	}
	return nil
}

// atSSO plays the browser at the fake EVE login: it signs in claims and returns the path and query
// of the redirect back to the application.
func (w world) atSSO(t *testing.T, authorize string, claims ssotest.Claims) string {
	t.Helper()
	w.sso.NextLogin(claims)
	resp, err := noFollow.Get(authorize)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("the fake login did not redirect back: %v %v", loc, err)
	}
	return loc.RequestURI()
}

// browserSignIn runs the whole browser sign-in and returns the session cookie.
func (w world) browserSignIn(t *testing.T, claims ssotest.Claims) *http.Cookie {
	t.Helper()
	start := w.do(t, "GET", "/api/v1/session/login", nil)
	start.Body.Close()
	binding := cookieNamed(start, "eve_login")
	if start.StatusCode != 303 || binding == nil {
		t.Fatalf("sign-in start: %d, login cookie %v", start.StatusCode, binding)
	}
	back := w.atSSO(t, start.Header.Get("Location"), claims)
	done := w.do(t, "GET", back, nil, binding)
	done.Body.Close()
	session := cookieNamed(done, "eve_session")
	if done.StatusCode != 303 || session == nil {
		t.Fatalf("sign-in callback: %d, session cookie %v", done.StatusCode, session)
	}
	return session
}

type me struct {
	Workspace  struct{ ID string }
	Characters []struct{ ID, Name string }
	CSRF       string `json:"csrf_token"`
	Modules    map[string]bool
}

func (w world) me(t *testing.T, c *http.Cookie) (int, me) {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/me", nil, c)
	var m me
	raw := body(t, resp)
	if resp.StatusCode == 200 {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("me: %v: %s", err, raw)
		}
	}
	return resp.StatusCode, m
}

// interact sends a signed interaction as Discord would and returns the decoded reply and all of
// its text.
func (w world) interact(t *testing.T, payload string) (status int, reply map[string]any, text string) {
	t.Helper()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req, _ := http.NewRequest("POST", w.url(app.DiscordPath), strings.NewReader(payload))
	req.Header.Set("X-Signature-Timestamp", ts)
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(w.priv, []byte(ts+payload))))
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := body(t, resp)
	_ = json.Unmarshal([]byte(raw), &reply)
	var parts []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			parts = append(parts, x)
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(reply)
	return resp.StatusCode, reply, strings.Join(parts, "\n")
}

func (w world) command(t *testing.T, user, name string) string {
	t.Helper()
	status, _, text := w.interact(t, `{"type":2,"data":{"name":"`+name+`"},"user":{"id":"`+user+`"}}`)
	if status != 200 {
		t.Fatalf("/%s: status %d", name, status)
	}
	return text
}

func (w world) press(t *testing.T, user, customID string) string {
	t.Helper()
	status, _, text := w.interact(t, `{"type":3,"data":{"custom_id":"`+customID+`"},"user":{"id":"`+user+`"}}`)
	if status != 200 {
		t.Fatalf("button: status %d", status)
	}
	return text
}

var buttonID = regexp.MustCompile(`acct:[a-z_]+:\d+:[A-Za-z0-9]+`)

// ask runs a command that needs a confirmation and returns the ids of its confirm and cancel
// buttons.
func (w world) ask(t *testing.T, user, command string) (yes, no string) {
	t.Helper()
	_, reply, _ := w.interact(t, `{"type":2,"data":{"name":"`+command+`"},"user":{"id":"`+user+`"}}`)
	raw, _ := json.Marshal(reply)
	ids := buttonID.FindAllString(string(raw), -1)
	if len(ids) != 2 {
		t.Fatalf("/%s: want two buttons, got %v in %s", command, ids, raw)
	}
	return ids[0], ids[1]
}

var linkIn = regexp.MustCompile(`https?://\S+`)

// discordLink runs /eve-login for a Discord user and the browser leg of it; it returns the page.
func (w world) discordLink(t *testing.T, user string, claims ssotest.Claims) string {
	t.Helper()
	text := w.command(t, user, "eve-login")
	authorize := linkIn.FindString(text)
	if authorize == "" {
		t.Fatalf("/eve-login gave no link: %q", text)
	}
	back := w.atSSO(t, authorize, claims)
	resp := w.do(t, "GET", back, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("link callback: %d", resp.StatusCode)
	}
	return body(t, resp)
}

func pilot(n uint64, name string) ssotest.Claims {
	return ssotest.Claims{Character: n, Name: name, Owner: "owner-" + name}
}

func TestStartRegistersTheAccountCommandsWithDiscord(t *testing.T) {
	w := newWorld(t)
	puts := w.dc.sent("PUT", "/commands")
	if len(puts) != 1 {
		t.Fatalf("%d command registrations, want 1", len(puts))
	}
	for _, name := range []string{"eve-login", "eve-logout", "eve-delete-account", "eve-profile", "eve-test-notification", "eve-dashboard"} {
		if !strings.Contains(puts[0].Raw, `"name":"`+name+`"`) {
			t.Errorf("command %s is not registered", name)
		}
	}
	if strings.Contains(w.log.String(), "bot-canary-token") {
		t.Fatal("the bot token reached the log")
	}
}

func TestStartFailsWhenDiscordRefusesTheBotWithoutLeakingTheToken(t *testing.T) {
	e := setup(t)
	dc := newFakeDiscord(t)
	dc.refuse = true
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	cfg := e.config(t, "DISCORD__PUBLIC_KEY", hex.EncodeToString(pub))
	_, err := app.StartWith(context.Background(), cfg, e.logger(), app.Options{DiscordBaseURL: dc.srv.URL})
	if err == nil || !strings.Contains(err.Error(), "discord") || strings.Contains(err.Error(), "bot-canary-token") {
		t.Fatalf("err = %v", err)
	}
}

func TestTheInteractionsEndpointRefusesWhatDiscordDidNotSign(t *testing.T) {
	w := newWorld(t)
	for name, hdr := range map[string]map[string]string{
		"no signature":  nil,
		"wrong key":     {"X-Signature-Timestamp": strconv.FormatInt(time.Now().Unix(), 10), "X-Signature-Ed25519": strings.Repeat("ab", 64)},
		"garbage":       {"X-Signature-Timestamp": "1", "X-Signature-Ed25519": "zz"},
		"stale and bad": {"X-Signature-Timestamp": "1", "X-Signature-Ed25519": strings.Repeat("00", 64)},
	} {
		req, _ := http.NewRequest("POST", w.url(app.DiscordPath), strings.NewReader(`{"type":2,"data":{"name":"eve-profile"},"user":{"id":"1001"}}`))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
	}
	if status, reply, _ := w.interact(t, `{"type":1}`); status != 200 || reply["type"] != float64(1) {
		t.Fatalf("a signed ping must be answered: %d %v", status, reply)
	}
}

func TestFreshBrowserConsentWorksAndAnOldSessionCannotEnter(t *testing.T) {
	w := newWorld(t)
	first := w.browserSignIn(t, pilot(90000001, "Alpha"))
	status, m := w.me(t, first)
	if status != 200 || len(m.Characters) != 1 || m.Characters[0].ID != "90000001" || m.Characters[0].Name != "Alpha" || !m.Modules["grants"] {
		t.Fatalf("me after sign-in: %d %+v", status, m)
	}
	// Grants are listed for the signed-in workspace only, and nothing without a session.
	if resp := w.do(t, "GET", "/api/v1/grants", nil, first); resp.StatusCode != 200 {
		t.Fatalf("grants with a session: %d", resp.StatusCode)
	}
	if resp := w.do(t, "GET", "/api/v1/grants", nil); resp.StatusCode != 401 {
		t.Fatalf("grants without a session: %d", resp.StatusCode)
	}
	// Sign out: the cookie is dead from then on, even though the browser still holds it.
	if resp := w.do(t, "POST", "/api/v1/session/logout", map[string]string{"Origin": origin}, first); resp.StatusCode != 403 {
		t.Fatalf("sign-out without the anti-forgery token: %d, want 403", resp.StatusCode)
	}
	out := w.do(t, "POST", "/api/v1/session/logout", map[string]string{"Origin": origin, "X-CSRF-Token": m.CSRF}, first)
	out.Body.Close()
	if out.StatusCode != 204 {
		t.Fatalf("sign-out: %d", out.StatusCode)
	}
	if status, _ := w.me(t, first); status != 401 {
		t.Fatalf("an ended session was accepted: %d", status)
	}
	// The returning pilot signs in afresh and reaches the same workspace and records.
	second := w.browserSignIn(t, pilot(90000001, "Alpha"))
	if second.Value == first.Value {
		t.Fatal("a new sign-in reused the old session")
	}
	status, again := w.me(t, second)
	if status != 200 || again.Workspace.ID != m.Workspace.ID || len(again.Characters) != 1 {
		t.Fatalf("returning pilot: %d %+v, first workspace %s", status, again, m.Workspace.ID)
	}
	if status, _ := w.me(t, first); status != 401 {
		t.Fatalf("the old session works again after a new sign-in: %d", status)
	}
	// A cookie nobody issued is refused too.
	if status, _ := w.me(t, &http.Cookie{Name: "eve_session", Value: "not-a-session"}); status != 401 {
		t.Fatalf("a forged session was accepted: %d", status)
	}
}

func TestTheSameUseCasesIsolateWorkspacesThroughBrowserAndDiscord(t *testing.T) {
	w := newWorld(t)
	alpha := w.browserSignIn(t, pilot(90000001, "Alpha"))
	if page := w.discordLink(t, "1001", pilot(90000002, "Bravo")); !strings.Contains(page, "Bravo") {
		t.Fatalf("link page: %q", page)
	}
	// Each entry point sees its own records only.
	if profile := w.command(t, "1001", "eve-profile"); !strings.Contains(profile, "Bravo") || strings.Contains(profile, "Alpha") {
		t.Fatalf("profile of 1001: %q", profile)
	}
	if profile := w.command(t, "1002", "eve-profile"); strings.Contains(profile, "Bravo") || strings.Contains(profile, "Alpha") || !strings.Contains(profile, "no EVE character") {
		t.Fatalf("profile of a user with nothing linked: %q", profile)
	}
	if _, m := w.me(t, alpha); len(m.Characters) != 1 || m.Characters[0].Name != "Alpha" {
		t.Fatalf("browser sees %+v", m.Characters)
	}
	if text := w.command(t, "1001", "eve-dashboard"); !strings.Contains(text, origin+"/app/") || !strings.Contains(text, "Bravo") || strings.Contains(text, "Alpha") {
		t.Fatalf("dashboard link of 1001: %q", text)
	}
	// Another user cannot press 1001's confirmation, and it stays usable for 1001.
	yes, no := w.ask(t, "1001", "eve-logout")
	if text := w.press(t, "1002", yes); !strings.Contains(text, "someone else") {
		t.Fatalf("a foreign press: %q", text)
	}
	if profile := w.command(t, "1001", "eve-profile"); !strings.Contains(profile, "Bravo") {
		t.Fatalf("a foreign press changed the account: %q", profile)
	}
	if text := w.press(t, "1001", no); !strings.Contains(text, "Cancelled") {
		t.Fatalf("cancel: %q", text)
	}
	if text := w.press(t, "1001", yes); !strings.Contains(text, "xpired") {
		t.Fatalf("a spent confirmation must not run: %q", text)
	}
	if profile := w.command(t, "1001", "eve-profile"); !strings.Contains(profile, "Bravo") {
		t.Fatalf("a replayed button changed the account: %q", profile)
	}
	// 1001 deletes the account; the other workspace is untouched.
	yes, _ = w.ask(t, "1001", "eve-delete-account")
	if text := w.press(t, "1001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if profile := w.command(t, "1001", "eve-profile"); strings.Contains(profile, "Bravo") {
		t.Fatalf("deleted account still shows its character: %q", profile)
	}
	if status, m := w.me(t, alpha); status != 200 || len(m.Characters) != 1 {
		t.Fatalf("another workspace was affected: %d %+v", status, m)
	}
}

func TestDeletingTheAccountInDiscordEndsTheBrowserSession(t *testing.T) {
	w := newWorld(t)
	session := w.browserSignIn(t, pilot(90000003, "Charlie"))
	w.discordLink(t, "1003", pilot(90000003, "Charlie"))
	if profile := w.command(t, "1003", "eve-profile"); !strings.Contains(profile, "Charlie") {
		t.Fatalf("the Discord user did not reach the browser's records: %q", profile)
	}
	yes, _ := w.ask(t, "1003", "eve-delete-account")
	if text := w.press(t, "1003", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if status, _ := w.me(t, session); status != 401 {
		t.Fatalf("the browser session survived the deletion: %d", status)
	}
	// Signing in again is a fresh start with the same pilot.
	fresh := w.browserSignIn(t, pilot(90000003, "Charlie"))
	if status, m := w.me(t, fresh); status != 200 || len(m.Characters) != 1 {
		t.Fatalf("fresh sign-in after deletion: %d %+v", status, m)
	}
	if status, _ := w.me(t, session); status != 401 {
		t.Fatalf("the deleted workspace's session works again: %d", status)
	}
}

func TestTheTestNotificationNeedsConsentAndSendsOnePrivateMessageThatCannotPing(t *testing.T) {
	w := newWorld(t)
	w.discordLink(t, "1004", pilot(90000004, "Delta"))
	yes, _ := w.ask(t, "1004", "eve-test-notification")
	if n := len(w.dc.sent("POST", "/messages")); n != 0 {
		t.Fatalf("a message was sent before the user agreed: %d", n)
	}
	if text := w.press(t, "1004", yes); !strings.Contains(text, "sent") {
		t.Fatalf("test notification: %q", text)
	}
	msgs := w.dc.sent("POST", "/messages")
	if len(msgs) != 1 {
		t.Fatalf("%d messages sent, want 1", len(msgs))
	}
	// The test message is sent once, after its cooldown slot was claimed, and never retried, so it
	// needs no nonce; the nonce of notifications is covered in platform/discord.
	b := msgs[0].Body
	if am, _ := b["allowed_mentions"].(map[string]any); am == nil || len(am["parse"].([]any)) != 0 {
		t.Fatalf("the message can ping: %v", b["allowed_mentions"])
	}
	if text := w.command(t, "1004", "eve-profile"); !strings.Contains(text, "working") {
		t.Fatalf("profile after a delivered test: %q", text)
	}
}

func TestGrantsRoutesAreIsolatedAndOfferNothingBeforeFeaturesExist(t *testing.T) {
	w := newWorld(t)
	a := w.browserSignIn(t, pilot(90000005, "Echo"))
	b := w.browserSignIn(t, pilot(90000006, "Foxtrot"))
	for _, c := range []*http.Cookie{a, b} {
		resp := w.do(t, "GET", "/api/v1/grants", nil, c)
		raw := body(t, resp)
		var got struct {
			Offers []any
			Grants []any
		}
		if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &got) != nil || len(got.Grants) != 0 || len(got.Offers) != 0 {
			t.Fatalf("grants list: %d %s", resp.StatusCode, raw)
		}
	}
	// Starting a consent or removing a grant needs the anti-forgery token.
	if resp := w.do(t, "POST", "/api/v1/grants", map[string]string{"Origin": origin}, a); resp.StatusCode != 403 {
		t.Fatalf("consent start without the anti-forgery token: %d", resp.StatusCode)
	}
	if resp := w.do(t, "DELETE", "/api/v1/grants/00000000000000000000000000000001", map[string]string{"Origin": origin}, a); resp.StatusCode != 403 {
		t.Fatalf("grant removal without the anti-forgery token: %d", resp.StatusCode)
	}
	// A consent state that nobody started never reaches EVE or the store.
	resp := w.do(t, "GET", "/auth/callback?state=g1.forged&code=x", nil, a)
	text := body(t, resp)
	if resp.StatusCode < 400 || strings.Contains(text, "Echo") {
		t.Fatalf("forged consent callback: %d %q", resp.StatusCode, text)
	}
}
