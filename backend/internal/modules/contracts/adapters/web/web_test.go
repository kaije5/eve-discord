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
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const (
	workspace = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	obID      = "cccccccccccccccccccccccccccccccc"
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

type fakeConsole struct {
	views map[string][]application.ObligationView
	err   error
	calls []string
	wss   []string
}

func (f *fakeConsole) note(a actor.Actor, call string) error {
	f.calls = append(f.calls, call)
	f.wss = append(f.wss, a.Workspace().String())
	return f.err
}

func (f *fakeConsole) Overview(_ context.Context, a actor.Actor) (application.Overview, error) {
	if err := f.err; err != nil {
		return application.Overview{}, err
	}
	return application.Overview{Obligations: f.views[a.Workspace().String()], ImportsEnabled: true, CommittedVolumeMicroM3: 7}, nil
}

func (f *fakeConsole) AddManual(_ context.Context, a actor.Actor, r application.ManualRequest) (application.ObligationView, error) {
	vol := "<nil>"
	if r.VolumeM3 != nil {
		vol = *r.VolumeM3
	}
	exp := "<nil>"
	if r.ExpiresAt != nil {
		exp = fmt.Sprint(int64(*r.ExpiresAt))
	}
	if err := f.note(a, fmt.Sprintf("add %s %v %v %s %s %s %s %s %q %d", r.Kind, deref(r.StartLocationID), deref(r.EndLocationID),
		r.IskIn, r.IskOut, r.Collateral, vol, exp, r.Title, len(r.Items))); err != nil {
		return application.ObligationView{}, err
	}
	return sample(r.Title), nil
}

func deref(v *uint64) any {
	if v == nil {
		return nil
	}
	return *v
}

func (f *fakeConsole) SetManualStatus(_ context.Context, a actor.Actor, oid string, s application.ManualStatus, v uint64) error {
	return f.note(a, fmt.Sprintf("status %s %d %d", oid, s, v))
}

func (f *fakeConsole) DeleteManual(_ context.Context, a actor.Actor, oid string, v uint64) error {
	return f.note(a, fmt.Sprintf("delete %s %d", oid, v))
}

func (f *fakeConsole) Acknowledge(_ context.Context, a actor.Actor, oid string, v uint64) error {
	return f.note(a, fmt.Sprintf("ack %s %d", oid, v))
}

func sample(title string) application.ObligationView {
	label := "Jita IV"
	vol, deadline := uint64(5_000_500_000), clock.Millis(1_800_000_000_000)
	iskIn, _ := money.NewPrice(100_000_050)
	collateral, _ := money.NewPrice(5_000_000_000)
	return application.ObligationView{ID: obID, Origin: "manual", Kind: "courier", Phase: "open", Title: title,
		Start: &application.PlaceView{ID: 60003760, Label: &label}, IskIn: iskIn, Collateral: collateral, VolumeMicroM3: &vol,
		DeadlineAt: &deadline, ItemsState: "sealed", AppraisalNote: "sealed", Reconciliation: "not_required", Version: 1,
		UpdatedAt: 1_700_000_000_000}
}

func newHandler(t *testing.T, c *fakeConsole) http.Handler {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, body string, signedIn bool, csrf bool) *httptest.ResponseRecorder {
	ws := ""
	if signedIn {
		ws = workspace
	}
	return doAs(h, method, path, body, ws, csrf)
}

func doAs(h http.Handler, method, path, body, ws string, csrf bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
	}
	if csrf {
		r.Header.Set("X-Test-Csrf", "ok")
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	return out
}

const courier = `{"kind":"courier","title":"hand-off","start_location_id":"60003760","end_location_id":"60008494","isk_in":"1000000.50",` +
	`"isk_out":"0","collateral":"50000000","volume_m3":"5000.5","expires_at_unix_ms":"1800000000000","items":[]}`

func TestReadingNeedsASessionAndIsPrivate(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	if rec := do(h, "GET", "/api/v1/obligations", "", false, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("%d", rec.Code)
	}
	rec := do(h, "GET", "/api/v1/obligations", "", true, false)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	body := decode(t, rec)
	if body["imports_enabled"] != true || body["reminders_enabled"] != false || body["committed_volume_micro_m3"] != "7" {
		t.Fatalf("%v", body)
	}
	if list, ok := body["obligations"].([]any); !ok || len(list) != 0 {
		t.Fatalf("lists are never null: %v", body)
	}
	if list, ok := body["sources"].([]any); !ok || len(list) != 0 {
		t.Fatalf("lists are never null: %v", body)
	}
}

func TestAWorkspaceReadsOnlyItsOwnObligationsWithIdsAndMoneyAsText(t *testing.T) {
	c := &fakeConsole{views: map[string][]application.ObligationView{workspace: {sample("mine")}}}
	h := newHandler(t, c)
	theirs := decode(t, doAs(h, "GET", "/api/v1/obligations", "", other, false))
	if len(theirs["obligations"].([]any)) != 0 {
		t.Fatalf("%v", theirs)
	}
	mine := decode(t, do(h, "GET", "/api/v1/obligations", "", true, false))
	o := mine["obligations"].([]any)[0].(map[string]any)
	want := map[string]any{"title": "mine", "isk_in": "100000050", "collateral": "5000000000", "volume_micro_m3": "5000500000",
		"deadline_at_unix_ms": "1800000000000", "appraisal_note": "sealed", "version": float64(1), "updated_at_unix_ms": "1700000000000",
		"character_id": nil, "contract_id": nil, "role": nil, "appraisal": nil}
	for k, v := range want {
		if o[k] != v {
			t.Errorf("%s: %v want %v", k, o[k], v)
		}
	}
	start := o["start"].(map[string]any)
	if start["label"] != "Jita IV" || start["id"] != "60003760" {
		t.Fatalf("%v", start)
	}
	for _, k := range []string{"items", "stock", "evidence"} {
		if l, ok := o[k].([]any); !ok || len(l) != 0 {
			t.Errorf("%s is %v", k, o[k])
		}
	}
}

func TestAnImportedViewKeepsExactTextForIdsAndPlacesAndNetEstimate(t *testing.T) {
	ch := id.NewCharacter(2_112_625_428)
	cid := uint64(18_446_744_073_709_551_000)
	role := "acceptor"
	net, _ := money.NewAmount(-12_345)
	v := sample("imported")
	v.Origin, v.Role, v.Character, v.ContractID = "esi", &role, &ch, &cid
	v.Appraisal = &application.AppraisalView{NetEstimate: &net}
	v.Evidence = []application.EvidenceView{{Kind: "accepted", Actor: 2_112_625_428, At: 5, FirstSeenAt: 6}}
	v.Stock = []application.StockCheckView{{Type: 35, Needed: 5}}
	c := &fakeConsole{views: map[string][]application.ObligationView{workspace: {v}}}
	o := decode(t, do(newHandler(t, c), "GET", "/api/v1/obligations", "", true, false))["obligations"].([]any)[0].(map[string]any)
	if o["character_id"] != "2112625428" || o["contract_id"] != "18446744073709551000" || o["role"] != "acceptor" {
		t.Fatalf("%v", o)
	}
	if a := o["appraisal"].(map[string]any); a["net_estimate"] != "-12345" || len(a["lines"].([]any)) != 0 {
		t.Fatalf("%v", a)
	}
	if e := o["evidence"].([]any)[0].(map[string]any); e["actor_id"] != "2112625428" || e["at_unix_ms"] != "5" {
		t.Fatalf("%v", e)
	}
	if s := o["stock"].([]any)[0].(map[string]any); s["available"] != nil || s["needed"] != float64(5) {
		t.Fatalf("%v", s)
	}
}

func TestChangesNeedASessionAndTokenAndDoNothingOtherwise(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	if rec := do(h, "POST", "/api/v1/obligations/manual", courier, true, false); rec.Code != http.StatusForbidden {
		t.Fatalf("%d", rec.Code)
	}
	if rec := do(h, "POST", "/api/v1/obligations/manual", courier, false, true); rec.Code != http.StatusUnauthorized {
		t.Fatalf("%d", rec.Code)
	}
	for _, r := range []struct{ method, path, body string }{
		{"PUT", "/api/v1/obligations/" + obID, `{"status":"done","version":1}`},
		{"DELETE", "/api/v1/obligations/" + obID + "?version=1", ""},
		{"POST", "/api/v1/obligations/" + obID + "/acknowledge", `{"version":1}`},
	} {
		if rec := do(h, r.method, r.path, r.body, true, false); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d", r.method, r.path, rec.Code)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("%v", c.calls)
	}
}

func TestManualEntriesAreAddedChangedAcknowledgedAndDeleted(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	added := do(h, "POST", "/api/v1/obligations/manual", courier, true, true)
	if added.Code != http.StatusOK || decode(t, added)["title"] != "hand-off" {
		t.Fatalf("%d %s", added.Code, added.Body)
	}
	uri := "/api/v1/obligations/" + obID
	for _, step := range []struct{ method, path, body string }{
		{"PUT", uri, `{"status":"done","version":1}`},
		{"PUT", uri, `{"status":"open","version":2}`},
		{"PUT", uri, `{"status":"cancelled","version":3}`},
		{"POST", uri + "/acknowledge", `{"version":4}`},
		{"DELETE", uri + "?version=5", ""},
	} {
		if rec := do(h, step.method, step.path, step.body, true, true); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("%s %s: %d %s", step.method, step.path, rec.Code, rec.Body)
		}
	}
	want := []string{
		`add courier 60003760 60008494 1000000.50 0 50000000 5000.5 1800000000000 "hand-off" 0`,
		fmt.Sprintf("status %s %d 1", obID, application.ManualDone),
		fmt.Sprintf("status %s %d 2", obID, application.ManualOpen),
		fmt.Sprintf("status %s %d 3", obID, application.ManualCancelled),
		"ack " + obID + " 4",
		"delete " + obID + " 5",
	}
	if strings.Join(c.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", c.calls)
	}
	for _, w := range c.wss {
		if w != workspace {
			t.Fatalf("a call acted for %s", w)
		}
	}
}

func TestOptionalFieldsDefaultAndItemsArePassedOn(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	body := `{"kind":"item_exchange","title":"swap","start_location_id":"60003760","items":[{"type_id":34,"quantity":5,"give":true}]}`
	if rec := do(h, "POST", "/api/v1/obligations/manual", body, true, true); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := c.calls[0]; got != `add item_exchange 60003760 <nil> 0 0 0 <nil> <nil> "swap" 1` {
		t.Fatalf("%s", got)
	}
}

func TestModuleFailuresBecomeFixedReplies(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	uri := "/api/v1/obligations/" + obID + "?version=1"
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{application.ErrNotFound, 404, "not_found"},
		{application.ErrDisabled, 404, "not_found"},
		{application.ErrConflict, 409, "conflict"},
		{application.ErrUnavailable, 503, "unavailable"},
		{errors.New("connection refused: postgres://user:secret@db"), 503, "unavailable"},
	} {
		c.err = tc.err
		rec := do(h, "DELETE", uri, "", true, true)
		if rec.Code != tc.status || decode(t, rec)["error"] != tc.code || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%v: %d %s", tc.err, rec.Code, rec.Body)
		}
	}
	c.err = application.Invalid("Choose an item.")
	rec := do(h, "DELETE", uri, "", true, true)
	body := decode(t, rec)
	if rec.Code != http.StatusBadRequest || body["error"] != "rejected" || body["message"] != "Choose an item." {
		t.Fatalf("%d %v", rec.Code, body)
	}
	c.err = application.ErrDisabled
	if rec := do(h, "GET", "/api/v1/obligations", "", true, false); rec.Code != http.StatusNotFound {
		t.Fatalf("a disabled module must look absent: %d", rec.Code)
	}
}

func TestMalformedRequestsNeverReachTheModule(t *testing.T) {
	c := &fakeConsole{}
	h := newHandler(t, c)
	uri := "/api/v1/obligations/" + obID
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/v1/obligations/manual", "not json"},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier"}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"t","start_location_id":"abc","items":[]}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"t","expires_at_unix_ms":"soon"}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"t","extra":1}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"t","items":[{"type_id":34}]}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"t"} {"kind":"x"}`},
		{"POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"` + strings.Repeat("x", 70_000) + `"}`},
		{"PUT", uri, `{"status":"sold","version":1}`},
		{"PUT", uri, `{"status":"done"}`},
		{"PUT", uri, `{"status":"done","version":1,"extra":true}`},
		{"DELETE", uri, ""},
		{"DELETE", uri + "?version=x", ""},
		{"DELETE", uri + "?version=-1", ""},
		{"POST", uri + "/acknowledge", `{}`},
		{"POST", uri + "/acknowledge", `{"version":"1"}`},
	} {
		if rec := do(h, tc.method, tc.path, tc.body, true, true); rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != "bad_request" {
			t.Errorf("%s %s %.40s: %d %s", tc.method, tc.path, tc.body, rec.Code, rec.Body)
		}
	}
	for _, bad := range []string{"not-an-id", strings.ToUpper(obID[:30]) + "AB", obID[:31], obID + "0"} {
		rec := do(h, "DELETE", "/api/v1/obligations/"+bad+"?version=1", "", true, true)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("%v", c.calls)
	}
}
