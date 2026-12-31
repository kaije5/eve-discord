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
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// auth is a stand-in for the accounts session check: the header names the workspace, and a
// mutation needs the token header the real check would demand.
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
	act, ok := a.Read(w, r)
	if !ok {
		return actor.Actor{}, false
	}
	if r.Header.Get("X-Test-Token") == "" {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return actor.Actor{}, false
	}
	return act, true
}

type replanCall struct {
	goal    string
	version uint64
	line    uint32
	policy  domain.Policy
}

type console struct {
	o       application.Overview
	goal    application.GoalView
	err     error
	seen    id.Workspace
	replans []replanCall
}

func (c *console) Overview(_ context.Context, a actor.Actor) (application.Overview, error) {
	c.seen = a.Workspace()
	return c.o, c.err
}

func (c *console) Replan(_ context.Context, a actor.Actor, goal string, version uint64, line uint32, p domain.Policy) (application.GoalView, error) {
	c.seen = a.Workspace()
	c.replans = append(c.replans, replanCall{goal, version, line, p})
	return c.goal, c.err
}

func send(t *testing.T, c *console, method, path, ws, body string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c, nil).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
		r.Header.Set("X-Test-Token", "t")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return out
}

const goalID = "0123456789abcdef0123456789abcdef"

func sample() application.GoalView {
	due, plan := clock.Millis(1_800_000_000_000), "plan-1"
	out := uint64(3)
	return application.GoalView{ID: goalID, Name: "Two Hulks", ProductTypeID: 1230, Units: 2, Source: inventory.CharacterSource(id.NewCharacter(1)),
		LocationID: 60_000_004, State: application.GoalActive, Version: 7, PlanID: &plan, InputsConsumed: true, DeliveredOutput: &out,
		SurplusExportable: 1, Exported: 0,
		Lines: []application.LinePosition{{LineNo: 1, Revision: 2, TypeID: 2000, Quantity: 3_000_000_000, Policy: domain.Wait, Received: 5,
			NeededNow: 1, ExpectedLocally: 2, StillToBuy: 3, ToBuild: 7, Blocked: true}},
		Suggestions: []application.SuggestionView{{ID: strings.Repeat("a", 32), LineNo: 1, LineRevision: 2, TypeID: 2000, Kind: application.Pickup,
			Quantity: 100, Status: application.Open, DueAt: &due, Received: 4}},
		Exceptions: []application.ExceptionView{{GoalID: goalID, LineNo: 1, Kind: application.MissedPickup}, {GoalID: goalID, LineNo: 1, Kind: application.CommittedOutdated}}}
}

func TestPlanningShowsGoalsWithTextQuantitiesAndTheStableTokens(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{o: application.Overview{Goals: []application.GoalView{sample()}, SuggestionsEnabled: true}}
	w := send(t, c, http.MethodGet, "/api/v1/planning", ws, "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if c.seen.String() != ws {
		t.Fatal("the workspace is the session's")
	}
	body := decode(t, w)
	if body["suggestions_enabled"] != true {
		t.Fatalf("%v", body)
	}
	g := body["goals"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{"id": goalID, "name": "Two Hulks", "product_type_id": float64(1230), "units": "2", "state": "active",
		"version": float64(7), "plan_id": "plan-1", "inputs_consumed": true, "delivered_output": "3", "surplus_exportable": "1", "exported": "0"} {
		if g[k] != want {
			t.Errorf("%s = %v, want %v", k, g[k], want)
		}
	}
	l := g["lines"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{"line_no": float64(1), "revision": float64(2), "type_id": float64(2000), "quantity": "3000000000",
		"policy": "wait", "received": "5", "needed_now": "1", "expected_locally": "2", "still_to_buy": "3", "to_build": "7", "blocked": true} {
		if l[k] != want {
			t.Errorf("line %s = %v, want %v", k, l[k], want)
		}
	}
	s := g["suggestions"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{"id": strings.Repeat("a", 32), "line_no": float64(1), "type_id": float64(2000), "kind": "pickup",
		"quantity": "100", "status": "open", "due_at_unix_ms": "1800000000000", "received": "4"} {
		if s[k] != want {
			t.Errorf("suggestion %s = %v, want %v", k, s[k], want)
		}
	}
	ex := g["exceptions"].([]any)
	if ex[0].(map[string]any)["kind"] != "missed_pickup" || ex[1].(map[string]any)["kind"] != "committed_outdated" {
		t.Fatalf("exceptions %v", ex)
	}
}

func TestAnEmptyWorkspaceShowsEmptyListsAndUnknownValuesAreNullNotZero(t *testing.T) {
	c := &console{o: application.Overview{}}
	body := decode(t, send(t, c, http.MethodGet, "/api/v1/planning", id.Random{}.Hex(), ""))
	if goals, ok := body["goals"].([]any); !ok || len(goals) != 0 || body["suggestions_enabled"] != false {
		t.Fatalf("%v", body)
	}
	g := sample()
	g.PlanID, g.DeliveredOutput = nil, nil
	g.Suggestions[0].DueAt = nil
	c = &console{o: application.Overview{Goals: []application.GoalView{g}}}
	got := decode(t, send(t, c, http.MethodGet, "/api/v1/planning", id.Random{}.Hex(), ""))["goals"].([]any)[0].(map[string]any)
	if got["plan_id"] != nil || got["delivered_output"] != nil || got["suggestions"].([]any)[0].(map[string]any)["due_at_unix_ms"] != nil {
		t.Fatalf("%v", got)
	}
	g.Lines, g.Suggestions, g.Exceptions = nil, nil, nil
	c = &console{o: application.Overview{Goals: []application.GoalView{g}}}
	got = decode(t, send(t, c, http.MethodGet, "/api/v1/planning", id.Random{}.Hex(), ""))["goals"].([]any)[0].(map[string]any)
	for _, k := range []string{"lines", "suggestions", "exceptions"} {
		if l, ok := got[k].([]any); !ok || len(l) != 0 {
			t.Fatalf("%s is %v, want []", k, got[k])
		}
	}
}

func TestReplanSendsVersionLineAndPolicyForTheSessionsWorkspace(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{goal: sample()}
	w := send(t, c, http.MethodPost, "/api/v1/planning/goals/"+goalID+"/lines/4/replan", ws, `{"version":9,"policy":"buy"}`)
	if w.Code != 200 || decode(t, w)["id"] != goalID {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(c.replans) != 1 || c.replans[0] != (replanCall{goalID, 9, 4, domain.Buy}) || c.seen.String() != ws {
		t.Fatalf("calls %+v workspace %s", c.replans, c.seen)
	}
}

func TestReplanRefusesWhatItCannotParseBeforeTheConsoleSeesIt(t *testing.T) {
	ws := id.Random{}.Hex()
	for name, tc := range map[string]struct{ path, body string }{
		"unknown policy":  {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"version":1,"policy":"maybe"}`},
		"unknown field":   {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"version":1,"policy":"buy","extra":1}`},
		"missing version": {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"policy":"buy"}`},
		"negative":        {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"version":-1,"policy":"buy"}`},
		"trailing":        {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"version":1,"policy":"buy"} {}`},
		"not json":        {"/api/v1/planning/goals/" + goalID + "/lines/1/replan", `nope`},
		"line not number": {"/api/v1/planning/goals/" + goalID + "/lines/x/replan", `{"version":1,"policy":"buy"}`},
		"line too large":  {"/api/v1/planning/goals/" + goalID + "/lines/4294967296/replan", `{"version":1,"policy":"buy"}`},
	} {
		t.Run(name, func(t *testing.T) {
			c := &console{}
			if w := send(t, c, http.MethodPost, tc.path, ws, tc.body); w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.replans) != 0 {
				t.Fatalf("%d %s, calls %d", w.Code, w.Body, len(c.replans))
			}
		})
	}
	// A malformed goal id cannot exist: it is not found and never reaches the console.
	c := &console{}
	for _, bad := range []string{"short", strings.ToUpper(goalID), goalID + "0"} {
		w := send(t, c, http.MethodPost, "/api/v1/planning/goals/"+bad+"/lines/1/replan", ws, `{"version":1,"policy":"buy"}`)
		if w.Code != 404 || len(c.replans) != 0 {
			t.Fatalf("%q: %d, calls %d", bad, w.Code, len(c.replans))
		}
	}
}

func TestFailuresMapToStableCodesWithoutTheCause(t *testing.T) {
	ws := id.Random{}.Hex()
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{application.ErrNotFound, 404, "not_found"},
		{application.ErrConflict, 409, "conflict"},
		{&application.Exceeds{Available: 3}, 409, "exceeds"},
		{application.ErrSuggestionsOff, 409, "suggestions_off"},
		{application.Unavailable(errors.New("pq: password authentication failed")), 503, "unavailable"},
		{errors.New("pq: relation planning_goals does not exist"), 503, "unavailable"},
	} {
		for _, call := range []func(*console) *httptest.ResponseRecorder{
			func(c *console) *httptest.ResponseRecorder {
				return send(t, c, http.MethodGet, "/api/v1/planning", ws, "")
			},
			func(c *console) *httptest.ResponseRecorder {
				return send(t, c, http.MethodPost, "/api/v1/planning/goals/"+goalID+"/lines/1/replan", ws, `{"version":1,"policy":"wait"}`)
			},
		} {
			w := call(&console{err: tc.err})
			body := decode(t, w)
			if w.Code != tc.status || body["error"] != tc.code || strings.Contains(w.Body.String(), "pq:") || strings.Contains(w.Body.String(), "planning_goals") {
				t.Fatalf("%v: %d %s", tc.err, w.Code, w.Body)
			}
		}
	}
	w := send(t, &console{err: application.Invalid("A goal needs 1 to 50 inputs.")}, http.MethodPost, "/api/v1/planning/goals/"+goalID+"/lines/1/replan", ws, `{"version":1,"policy":"wait"}`)
	body := decode(t, w)
	if w.Code != 400 || body["error"] != "rejected" || body["message"] != "A goal needs 1 to 50 inputs." {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestEveryRouteNeedsASessionAndAMutationNeedsTheToken(t *testing.T) {
	c := &console{o: application.Overview{}, goal: sample()}
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/planning", ""},
		{http.MethodPost, "/api/v1/planning/goals/" + goalID + "/lines/1/replan", `{"version":1,"policy":"buy"}`},
	} {
		if w := send(t, c, r.method, r.path, "", r.body); w.Code != 401 {
			t.Fatalf("%s %s without a session: %d", r.method, r.path, w.Code)
		}
	}
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c, nil).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/planning/goals/"+goalID+"/lines/1/replan", strings.NewReader(`{"version":1,"policy":"buy"}`))
	req.Header.Set("X-Test-Workspace", id.Random{}.Hex())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 || len(c.replans) != 0 {
		t.Fatalf("a mutation without the token: %d, calls %d", w.Code, len(c.replans))
	}
}
