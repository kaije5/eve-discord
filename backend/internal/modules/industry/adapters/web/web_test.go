package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const planID = "0123456789abcdef0123456789abcdef"

// auth is a stand-in for the accounts session check: the header names the workspace.
type auth struct{}

func (auth) Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	ws, err := id.ParseWorkspace(r.Header.Get("X-Test-Workspace"))
	if err != nil {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (a auth) Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) { return a.Read(w, r) }

type console struct {
	o     industry.Overview
	plan  industry.PlanView
	err   error
	calls []string
	seen  id.Workspace
}

func (c *console) Overview(_ context.Context, ws id.Workspace) (industry.Overview, error) {
	c.seen = ws
	return c.o, c.err
}

func (c *console) Deliver(_ context.Context, ws id.Workspace, plan string, quantity uint64) (industry.PlanView, error) {
	c.seen = ws
	c.calls = append(c.calls, fmt.Sprintf("deliver %s %d", plan, quantity))
	return c.plan, c.err
}

func send(t *testing.T, c *console, method, path, ws, body string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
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

func finished() industry.PlanView {
	end := clock.Millis(1_700_000_000_000)
	return industry.PlanView{
		ID: planID, Name: "Rifters", BlueprintID: "b1", ProductType: 587, Runs: 5, Status: industry.Finished,
		EndsAt: &end, ExpectedOutput: 5, Version: 3,
		Inputs: []industry.PlanInputView{{Type: 34, Quantity: 1_000_000_000_000, ReservationHeld: true}},
	}
}

func sample() industry.Overview {
	runs, owner := uint64(5), id.NewCharacter(2_112_625_428)
	return industry.Overview{
		PlansEnabled: true,
		Blueprints: []industry.BlueprintView{{
			ID: "b1", BlueprintType: 582, ProductType: 587, ProductPerRun: 1, Kind: industry.Copy, RunsRemaining: &runs,
			CommittedRuns: 5, ME: 10, TE: 20, Owner: &owner, RecipeVersion: "sde:R1:abc",
		}},
		Plans: []industry.PlanView{finished()},
	}
}

func TestTheOverviewShowsStatusWordsRunsAndOwnersAsText(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{o: sample()}
	w := send(t, c, http.MethodGet, "/api/v1/industry", ws, "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if c.seen.String() != ws {
		t.Fatal("the workspace is the session's")
	}
	body := decode(t, w)
	if body["plans_enabled"] != true {
		t.Fatalf("%v", body)
	}
	plan := body["plans"].([]any)[0].(map[string]any)
	if plan["status"] != "finished" || plan["ends_at_unix_ms"] != "1700000000000" || plan["install_fee"] != nil ||
		plan["delivered_output"] != nil || plan["runs"] != "5" || plan["expected_output"] != "5" || plan["version"] != float64(3) {
		t.Fatalf("plan %v", plan)
	}
	in := plan["inputs"].([]any)[0].(map[string]any)
	if in["quantity"] != "1000000000000" || in["type_id"] != float64(34) || in["reservation_held"] != true {
		t.Fatalf("input %v", in)
	}
	bp := body["blueprints"].([]any)[0].(map[string]any)
	if bp["kind"] != "copy" || bp["runs_remaining"] != "5" || bp["committed_runs"] != "5" || bp["owner_character_id"] != "2112625428" ||
		bp["me_level"] != float64(10) || bp["te_level"] != float64(20) || bp["recipe_version"] != "sde:R1:abc" {
		t.Fatalf("blueprint %v", bp)
	}
}

func TestAnOriginalHasNoRunLimitAndAHandTypedBlueprintNoOwner(t *testing.T) {
	o := industry.Overview{Blueprints: []industry.BlueprintView{{ID: "b2", BlueprintType: 1, ProductType: 2, Kind: industry.Original, RecipeVersion: "manual"}}}
	body := decode(t, send(t, &console{o: o}, http.MethodGet, "/api/v1/industry", id.Random{}.Hex(), ""))
	bp := body["blueprints"].([]any)[0].(map[string]any)
	if bp["kind"] != "original" || bp["runs_remaining"] != nil || bp["owner_character_id"] != nil || bp["committed_runs"] != "0" {
		t.Fatalf("%v", bp)
	}
	if body["plans_enabled"] != false {
		t.Fatal("plans are frozen when the overview says so")
	}
}

func TestAPlanShowsItsInstallFeeAndDeliveredOutputOnlyWhenKnown(t *testing.T) {
	fee, _ := money.NewPrice(1_234_567)
	got := uint64(4)
	p := finished()
	p.InstallFee, p.DeliveredOutput, p.Status = &fee, &got, industry.Delivered
	body := decode(t, send(t, &console{o: industry.Overview{Plans: []industry.PlanView{p}}}, http.MethodGet, "/api/v1/industry", id.Random{}.Hex(), ""))
	plan := body["plans"].([]any)[0].(map[string]any)
	if plan["install_fee"] != "12345.67" || plan["delivered_output"] != "4" || plan["status"] != "delivered" {
		t.Fatalf("%v", plan)
	}
}

func TestEmptyListsAreEmptyArraysNotNull(t *testing.T) {
	w := send(t, &console{}, http.MethodGet, "/api/v1/industry", id.Random{}.Hex(), "")
	if got := strings.TrimSpace(w.Body.String()); got != `{"plans_enabled":false,"blueprints":[],"plans":[]}` {
		t.Fatalf("%s", got)
	}
}

func TestDeliveryIsRecordedAndAnswersWithThePlan(t *testing.T) {
	delivered := finished()
	delivered.Status = industry.Delivered
	c := &console{plan: delivered}
	ws := id.Random{}.Hex()
	w := send(t, c, http.MethodPost, "/api/v1/industry/plans/"+planID+"/deliver", ws, `{"quantity":2}`)
	if w.Code != 200 || decode(t, w)["status"] != "delivered" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(c.calls) != 1 || c.calls[0] != "deliver "+planID+" 2" || c.seen.String() != ws {
		t.Fatalf("calls %v", c.calls)
	}
}

func TestAnUnauthenticatedRequestNeverReachesTheConsole(t *testing.T) {
	for _, call := range [][3]string{
		{http.MethodGet, "/api/v1/industry", ""},
		{http.MethodPost, "/api/v1/industry/plans/" + planID + "/deliver", `{"quantity":2}`},
	} {
		c := &console{}
		if w := send(t, c, call[0], call[1], "", call[2]); w.Code != http.StatusUnauthorized || len(c.calls) != 0 || !c.seen.IsZero() {
			t.Errorf("%v: %d", call, w.Code)
		}
	}
}

func TestABadDeliverBodyIsRefusedWithoutCallingTheConsole(t *testing.T) {
	for _, body := range []string{``, `{}`, `{"quantity":"x"}`, `{"quantity":null}`, `{"quantity":-1}`, `{"quantity":1.5}`,
		`{"quantity":2,"extra":1}`, `{"quantity":2} {"quantity":3}`, `[2]`, `{`} {
		c := &console{}
		w := send(t, c, http.MethodPost, "/api/v1/industry/plans/"+planID+"/deliver", id.Random{}.Hex(), body)
		if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"error":"bad_request"}` || len(c.calls) != 0 {
			t.Errorf("%q: %d %s calls=%v", body, w.Code, w.Body, c.calls)
		}
	}
}

func TestErrorsMapToTheDocumentedAnswersAndLeakNoCause(t *testing.T) {
	cases := []struct {
		err    error
		status int
		body   string
	}{
		{industry.ErrNotFound, 404, `{"error":"not_found"}`},
		{industry.ErrConflict, 409, `{"error":"conflict"}`},
		{industry.ErrFrozen, 409, `{"error":"frozen"}`},
		{&industry.ShortfallError{Lines: []industry.ShortfallLine{{Type: 34, Needed: 5, Available: 1}}}, 409, `{"error":"shortfall"}`},
		{industry.Invalid("the quantity is more than the plan makes"), 400, `{"error":"rejected","message":"the quantity is more than the plan makes"}`},
		{industry.ErrUnavailable, 503, `{"error":"unavailable"}`},
		{errors.New("pq: relation industry_plans is gone, host db.internal"), 503, `{"error":"unavailable"}`},
	}
	for _, c := range cases {
		for _, call := range [][3]string{
			{http.MethodGet, "/api/v1/industry", ""},
			{http.MethodPost, "/api/v1/industry/plans/" + planID + "/deliver", `{"quantity":2}`},
		} {
			w := send(t, &console{err: c.err}, call[0], call[1], id.Random{}.Hex(), call[2])
			if w.Code != c.status || strings.TrimSpace(w.Body.String()) != c.body {
				t.Errorf("%v on %s: %d %s", c.err, call[0], w.Code, w.Body)
			}
		}
	}
}
