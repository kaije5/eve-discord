package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// auth is a stand-in for the accounts session check: the header names the workspace, and mutating
// requests also need the "X-Test-Csrf: ok" header.
type auth struct{}

func (auth) Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	ws, err := id.ParseWorkspace(r.Header.Get("X-Test-Workspace"))
	if err != nil {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (a auth) Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	if r.Header.Get("X-Test-Csrf") != "ok" {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return actor.Actor{}, false
	}
	return a.Read(w, r)
}

type fakeSvc struct {
	grants   []application.View
	err      error
	started  []startCall
	removed  []id.Grant
	startURL string
	startErr error
	delErr   error
}

type startCall struct {
	ws       id.Workspace
	ch       id.Character
	features []string
}

func (f *fakeSvc) List(context.Context, actor.Actor) ([]application.View, error) {
	return f.grants, f.err
}
func (f *fakeSvc) Offers() []domain.Feature {
	return []domain.Feature{{Name: "assets", Scopes: []string{"esi-assets.read_assets.v1"}}}
}
func (f *fakeSvc) StartConsent(_ context.Context, a actor.Actor, ch id.Character, features []string) (string, error) {
	f.started = append(f.started, startCall{a.Workspace(), ch, features})
	return f.startURL, f.startErr
}
func (f *fakeSvc) DisconnectGrant(_ context.Context, _ actor.Actor, g id.Grant) error {
	f.removed = append(f.removed, g)
	return f.delErr
}

func newHandler(t *testing.T, svc *fakeSvc) http.Handler {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, svc).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func wsID(t *testing.T) string {
	t.Helper()
	return id.Random{}.Hex()
}

func do(h http.Handler, method, path, body, ws string, csrf bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
	}
	if csrf {
		r.Header.Set("X-Test-Csrf", "ok")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %q", rec.Body.String())
	}
	return body.Error, body.Message
}

func TestListShowsOffersAndGrantsWithoutAnyCredentialField(t *testing.T) {
	gid, _ := id.ParseGrant(id.Random{}.Hex())
	svc := &fakeSvc{grants: []application.View{{ID: gid, Character: id.NewCharacter(2112625428), Features: []string{"assets"},
		Scopes: []string{"esi-assets.read_assets.v1"}, Status: domain.Active, CreatedAt: clock.Millis(5), UpdatedAt: clock.Millis(6)}}}
	rec := do(newHandler(t, svc), http.MethodGet, "/api/v1/grants", "", wsID(t), false)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got struct {
		Offers []struct {
			ID     string   `json:"id"`
			Scopes []string `json:"scopes"`
		} `json:"offers"`
		Grants []map[string]any `json:"grants"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Offers) != 1 || got.Offers[0].ID != "assets" || len(got.Grants) != 1 {
		t.Fatalf("%s", rec.Body)
	}
	g := got.Grants[0]
	if g["id"] != gid.String() || g["character_id"] != "2112625428" || g["status"] != "active" {
		t.Fatalf("%v", g)
	}
	if s, ok := g["sources"].([]any); !ok || len(s) != 0 {
		t.Fatalf("sources must be an empty list, not null: %v", g["sources"])
	}
	for _, banned := range []string{"owner", "cipher", "key_id", "token", "refresh"} {
		if strings.Contains(strings.ToLower(rec.Body.String()), banned) {
			t.Fatalf("response mentions %q: %s", banned, rec.Body)
		}
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("grants must not be cached")
	}
}

func TestListWithNoGrantsAndNoOffersReturnsEmptyArrays(t *testing.T) {
	rec := do(newHandler(t, &fakeSvc{}), http.MethodGet, "/api/v1/grants", "", wsID(t), false)
	if !strings.Contains(rec.Body.String(), `"grants":[]`) {
		t.Fatalf("%s", rec.Body)
	}
}

func TestUnauthenticatedRequestsNeverReachTheService(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/grants", ""},
		{http.MethodPost, "/api/v1/grants", `{"character_id":"1","features":["assets"]}`},
		{http.MethodDelete, "/api/v1/grants/" + id.Random{}.Hex(), ""},
	} {
		rec := do(h, c.method, c.path, c.body, "", true)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: %d", c.method, c.path, rec.Code)
		}
	}
	if len(svc.started)+len(svc.removed) != 0 {
		t.Fatal("service reached without a session")
	}
}

func TestMutationsNeedTheAntiForgeryCheck(t *testing.T) {
	svc := &fakeSvc{startURL: "https://login.example.test/x"}
	h := newHandler(t, svc)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/grants", `{"character_id":"1","features":["assets"]}`},
		{http.MethodDelete, "/api/v1/grants/" + id.Random{}.Hex(), ""},
	} {
		if rec := do(h, c.method, c.path, c.body, wsID(t), false); rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", c.method, rec.Code)
		}
	}
	if len(svc.started)+len(svc.removed) != 0 {
		t.Fatal("a forged request reached the service")
	}
}

func TestStartConsentPassesTheSessionWorkspaceAndReturnsTheAuthorizeURL(t *testing.T) {
	svc := &fakeSvc{startURL: "https://login.example.test/authorize?state=g1.x"}
	ws := wsID(t)
	rec := do(newHandler(t, svc), http.MethodPost, "/api/v1/grants", `{"character_id":"2112625428","features":["assets"]}`, ws, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"authorize_url":"https://login.example.test/authorize?state=g1.x"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(svc.started) != 1 || svc.started[0].ws.String() != ws || svc.started[0].ch != id.NewCharacter(2112625428) || svc.started[0].features[0] != "assets" {
		t.Fatalf("%+v", svc.started)
	}
}

func TestStartConsentRefusals(t *testing.T) {
	rej := domain.Rejected(domain.MsgUnknownFeature)
	for name, c := range map[string]struct {
		body   string
		err    error
		status int
		code   string
		msg    string
	}{
		"not json":              {"nope", nil, 400, "bad_request", ""},
		"character not a digit": {`{"character_id":"abc","features":["assets"]}`, nil, 400, "bad_request", ""},
		"character missing":     {`{"features":["assets"]}`, nil, 400, "bad_request", ""},
		"unknown field":         {`{"character_id":"1","features":[],"workspace":"x"}`, nil, 400, "bad_request", ""},
		"rejected consent":      {`{"character_id":"1","features":["x"]}`, rej, 400, "rejected", domain.MsgUnknownFeature},
		"foreign character":     {`{"character_id":"1","features":["assets"]}`, domain.ErrNotFound, 404, "not_found", ""},
		"storage down":          {`{"character_id":"1","features":["assets"]}`, domain.ErrUnavailable, 503, "unavailable", ""},
		"oversized body":        {`{"character_id":"1","features":["` + strings.Repeat("a", 10_000) + `"]}`, nil, 400, "bad_request", ""},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeSvc{startErr: c.err}
			rec := do(newHandler(t, svc), http.MethodPost, "/api/v1/grants", c.body, wsID(t), true)
			code, msg := errorOf(t, rec)
			if rec.Code != c.status || code != c.code || msg != c.msg {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestDisconnect(t *testing.T) {
	gid := id.Random{}.Hex()
	for name, c := range map[string]struct {
		path   string
		err    error
		status int
		calls  int
	}{
		"own grant":          {"/api/v1/grants/" + gid, nil, 204, 1},
		"foreign or unknown": {"/api/v1/grants/" + gid, domain.ErrNotFound, 404, 1},
		"malformed id":       {"/api/v1/grants/not-an-id", nil, 404, 0},
		"upper-case id":      {"/api/v1/grants/" + strings.ToUpper(gid), nil, 404, 0},
		"storage down":       {"/api/v1/grants/" + gid, domain.ErrUnavailable, 503, 1},
		"a refresh holds it": {"/api/v1/grants/" + gid, errors.Join(domain.ErrBusy), 503, 1},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeSvc{delErr: c.err}
			rec := do(newHandler(t, svc), http.MethodDelete, c.path, "", wsID(t), true)
			if rec.Code != c.status || len(svc.removed) != c.calls {
				t.Fatalf("%d %s calls %d", rec.Code, rec.Body, len(svc.removed))
			}
		})
	}
}
