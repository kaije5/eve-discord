package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// auth stands in for the accounts session check: a header names the workspace, and a mutation
// is refused like the real check refuses a missing token or a foreign origin.
type auth struct{}

func refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, code)
}

func (auth) Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	ws, err := id.ParseWorkspace(r.Header.Get("X-Test-Workspace"))
	if err != nil {
		refuse(w, http.StatusUnauthorized, "unauthenticated")
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (a auth) Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	if r.Header.Get("X-Test-Forbidden") != "" {
		refuse(w, http.StatusForbidden, "forbidden")
		return actor.Actor{}, false
	}
	return a.Read(w, r)
}

type console struct {
	view    attention.View
	actErr  error
	overErr error
	calls   []string
	seenWS  id.Workspace
}

func (c *console) Overview(_ context.Context, a actor.Actor) (attention.View, error) {
	c.seenWS = a.Workspace()
	c.calls = append(c.calls, "overview")
	return c.view, c.overErr
}

func (c *console) Snooze(_ context.Context, a actor.Actor, key string) error {
	c.seenWS = a.Workspace()
	c.calls = append(c.calls, "snooze "+key)
	return c.actErr
}

func (c *console) Unsnooze(_ context.Context, a actor.Actor, key string) error {
	c.seenWS = a.Workspace()
	c.calls = append(c.calls, "unsnooze "+key)
	return c.actErr
}

type itemJSON struct {
	Key      string        `json:"key"`
	Source   string        `json:"source"`
	Band     string        `json:"band"`
	Rank     uint8         `json:"rank"`
	Due      *clock.Millis `json:"due_unix_ms"`
	Title    string        `json:"title"`
	Detail   *string       `json:"detail"`
	Link     string        `json:"link"`
	Observed *clock.Millis `json:"observed_at_unix_ms"`
	Evidence string        `json:"evidence"`
}

type viewJSON struct {
	Items   []itemJSON `json:"items"`
	Snoozed []itemJSON `json:"snoozed"`
	Sources []struct {
		Module string `json:"module"`
		State  string `json:"state"`
	} `json:"sources"`
	Error string `json:"error"`
}

type exampleJSON struct {
	Name    string `json:"name"`
	As      string `json:"as"`
	Console struct {
		Today       *viewJSON `json:"today"`
		ActionError string    `json:"action_error"`
	} `json:"console"`
	Request struct {
		Method string `json:"method"`
		Path   string `json:"path"`
		CSRF   string `json:"csrf"`
		Origin string `json:"origin"`
	} `json:"request"`
	Response struct {
		Status       int               `json:"status"`
		Headers      map[string]string `json:"headers"`
		Body         json.RawMessage   `json:"body"`
		ConsoleCalls []string          `json:"console_calls"`
	} `json:"response"`
}

type fileJSON struct {
	Capability string        `json:"capability"`
	Version    int           `json:"version"`
	Notes      string        `json:"notes"`
	Examples   []exampleJSON `json:"examples"`
}

func toView(t *testing.T, v viewJSON) attention.View {
	t.Helper()
	conv := func(in []itemJSON) []attention.Item {
		var out []attention.Item
		for _, i := range in {
			b, ok := attention.ParseBand(i.Band)
			if !ok {
				t.Fatalf("band %q", i.Band)
			}
			out = append(out, attention.Item{Key: i.Key, Source: i.Source, Band: b, Rank: i.Rank, Due: i.Due, Title: i.Title,
				Detail: i.Detail, Link: i.Link, ObservedAt: i.Observed, Evidence: i.Evidence})
		}
		return out
	}
	out := attention.View{Items: conv(v.Items), Snoozed: conv(v.Snoozed)}
	for _, s := range v.Sources {
		st := attention.SourceOK
		if s.State == "unavailable" {
			st = attention.SourceUnavailable
		}
		out.Sources = append(out.Sources, attention.SourceReport{Module: s.Module, State: st})
	}
	return out
}

func errOf(code string) error {
	switch code {
	case "not_found":
		return attention.ErrNotFound
	case "too_many":
		return attention.ErrTooMany
	case "unavailable":
		return fmt.Errorf("storage: %w", attention.ErrTodayDown)
	}
	return nil
}

func send(t *testing.T, c *console, method, path, ws string, forbidden bool) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, nil)
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
	}
	if forbidden {
		r.Header.Set("X-Test-Forbidden", "1")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestHandlerAnswersTheFrozenTodayExamples replays contracts/cases/http/today.json: status, the
// headers it names, the body, and the mutations the console saw.
func TestHandlerAnswersTheFrozenTodayExamples(t *testing.T) {
	var f fileJSON
	cases.Load(t, "cases/http/today.json", &f)
	if len(f.Examples) < 12 {
		t.Fatalf("only %d examples", len(f.Examples))
	}
	for _, e := range f.Examples {
		t.Run(e.Name, func(t *testing.T) {
			c := &console{}
			if tv := e.Console.Today; tv != nil {
				c.view = toView(t, *tv)
				c.overErr = errOf(tv.Error)
			}
			c.actErr = errOf(e.Console.ActionError)
			ws := id.Random{}.Hex()
			if e.As == "anonymous" {
				ws = ""
			}
			forbidden := e.Request.CSRF == "missing" || e.Request.Origin == "wrong"
			w := send(t, c, e.Request.Method, e.Request.Path, ws, forbidden)
			if w.Code != e.Response.Status {
				t.Fatalf("status %d, want %d: %s", w.Code, e.Response.Status, w.Body)
			}
			for k, want := range e.Response.Headers {
				if got := w.Header().Get(k); got != want {
					t.Errorf("header %s = %q, want %q", k, got, want)
				}
			}
			var got, want any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("%v: %s", err, w.Body)
			}
			if err := json.Unmarshal(e.Response.Body, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("body\n got %s\nwant %s", w.Body, e.Response.Body)
			}
			if e.Response.ConsoleCalls != nil && e.Request.Method != http.MethodGet {
				calls := []string{}
				calls = append(calls, c.calls...)
				if !reflect.DeepEqual(calls, e.Response.ConsoleCalls) {
					t.Errorf("console calls %v, want %v", calls, e.Response.ConsoleCalls)
				}
			}
		})
	}
}

func TestTheWorkspaceIsTheSessionsAndNothingInTheRequest(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{}
	w := send(t, c, http.MethodPut, "/api/v1/today/snoozes/colonies%3Ax?workspace=ffffffffffffffffffffffffffffffff", ws, false)
	if w.Code != 200 || c.seenWS.String() != ws {
		t.Fatalf("%d ws=%s", w.Code, c.seenWS)
	}
}

func TestAKeyOfExactlyTheLimitReachesTheConsoleAndOneMoreDoesNot(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{}
	if w := send(t, c, http.MethodPut, "/api/v1/today/snoozes/"+strings.Repeat("k", 200), ws, false); w.Code != 200 {
		t.Fatalf("200 bytes: %d", w.Code)
	}
	if w := send(t, c, http.MethodDelete, "/api/v1/today/snoozes/"+strings.Repeat("k", 201), ws, false); w.Code != 404 {
		t.Fatalf("201 bytes: %d", w.Code)
	}
	if len(c.calls) != 1 {
		t.Fatalf("calls %v", c.calls)
	}
}

func TestAnUnclassifiedFailureNeverShowsItsCause(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{overErr: fmt.Errorf("pq: password authentication failed for user eve")}
	w := send(t, c, http.MethodGet, "/api/v1/today", ws, false)
	if w.Code != 503 || strings.Contains(w.Body.String(), "password") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
