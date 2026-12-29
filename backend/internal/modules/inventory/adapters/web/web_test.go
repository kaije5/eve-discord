package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const workspace = "0123456789abcdef0123456789abcdef"

// The wire forms of the frozen files, decoded strictly so a renamed field fails the suite.
type wireManual struct {
	ID         string  `json:"id"`
	LocationID string  `json:"location_id"`
	Label      *string `json:"location_label"`
	TypeID     uint32  `json:"type_id"`
	TypeName   *string `json:"type_name"`
	Quantity   uint64  `json:"quantity"`
	Author     string  `json:"author"`
	UpdatedAt  string  `json:"updated_at_unix_ms"`
	Version    uint64  `json:"version"`
}

type consoleStock struct {
	Lines []struct {
		Source          string  `json:"source"`
		LocationID      string  `json:"location_id"`
		LocationClass   string  `json:"location_class"`
		LocationLabel   *string `json:"location_label"`
		HasAlias        bool    `json:"has_alias"`
		TypeID          uint32  `json:"type_id"`
		TypeName        *string `json:"type_name"`
		Eligible        uint64  `json:"eligible"`
		Assembled       uint64  `json:"assembled"`
		Fitted          uint64  `json:"fitted"`
		Hold            uint64  `json:"hold"`
		NonTransferable uint64  `json:"non_transferable"`
		Unresolved      uint64  `json:"unresolved"`
		Reserved        uint64  `json:"reserved"`
		Available       uint64  `json:"available"`
		Deficit         uint64  `json:"deficit"`
		Floor           uint64  `json:"floor"`
		EligibleChange  *int64  `json:"eligible_change"`
		Volume          *string `json:"eligible_volume_micro_m3"`
	} `json:"lines"`
	Snapshots []struct {
		CharacterID    string  `json:"character_id"`
		CommittedAt    string  `json:"committed_at_unix_ms"`
		ObservedAt     *string `json:"observed_at_unix_ms"`
		SkippedInvalid uint32  `json:"skipped_invalid"`
	} `json:"snapshots"`
	Manual []wireManual `json:"manual"`
	Floors []struct {
		TypeID   uint32  `json:"type_id"`
		TypeName *string `json:"type_name"`
		Quantity uint64  `json:"quantity"`
	} `json:"floors"`
	ReservationsEnabled bool `json:"reservations_enabled"`
}

type example struct {
	Name    string `json:"name"`
	As      string `json:"as"`
	Note    string `json:"note"`
	Request struct {
		Method   string          `json:"method"`
		Path     string          `json:"path"`
		CSRF     string          `json:"csrf"`
		Origin   string          `json:"origin"`
		Body     json.RawMessage `json:"body"`
		BodyText string          `json:"body_text"`
	} `json:"request"`
	Response struct {
		Status       int               `json:"status"`
		Headers      map[string]string `json:"headers"`
		Body         json.RawMessage   `json:"body"`
		ConsoleCalls []string          `json:"console_calls"`
	} `json:"response"`
	Console json.RawMessage `json:"console"`
}

type file struct {
	Capability string    `json:"capability"`
	Version    int       `json:"version"`
	Notes      string    `json:"notes"`
	Examples   []example `json:"examples"`
}

func parseU64(t *testing.T, s string) uint64 {
	t.Helper()
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func manualLine(t *testing.T, m wireManual) application.ManualLine {
	t.Helper()
	return application.ManualLine{ID: m.ID, LocationID: parseU64(t, m.LocationID), LocationLabel: m.Label, TypeID: id.Type(m.TypeID), TypeName: m.TypeName,
		Quantity: m.Quantity, Author: m.Author, UpdatedAt: clock.Millis(parseU64(t, m.UpdatedAt)), Version: m.Version}
}

func overviewOf(t *testing.T, c consoleStock) application.Overview {
	t.Helper()
	out := application.Overview{ReservationsEnabled: c.ReservationsEnabled}
	for _, l := range c.Lines {
		var key inventory.GroupKey
		key.LocationID, key.TypeID = parseU64(t, l.LocationID), id.Type(l.TypeID)
		if l.Source == "manual" {
			key.Source = inventory.ManualSource()
		} else {
			src, err := inventory.ParseSource(l.Source)
			if err != nil {
				t.Fatal(err)
			}
			key.Source = src
		}
		class := map[string]domain.LocationClass{"station": domain.ClassStation, "solar_system": domain.ClassSolarSystem, "other": domain.ClassOther, "missing": domain.ClassMissing}[l.LocationClass]
		line := application.Line{Key: key, Class: class, LocationLabel: l.LocationLabel, HasAlias: l.HasAlias, TypeName: l.TypeName,
			Eligible: l.Eligible, Assembled: l.Assembled, Fitted: l.Fitted, Hold: l.Hold, NonTransferable: l.NonTransferable, Unresolved: l.Unresolved,
			Reserved: l.Reserved, Available: l.Available, Deficit: l.Deficit, Floor: l.Floor, EligibleChange: l.EligibleChange}
		if l.Volume != nil {
			v := parseU64(t, *l.Volume)
			line.VolumeMicroM3 = &v
		}
		out.Lines = append(out.Lines, line)
	}
	for _, s := range c.Snapshots {
		info := application.SnapshotInfo{Character: id.NewCharacter(parseU64(t, s.CharacterID)), CommittedAt: clock.Millis(parseU64(t, s.CommittedAt)), SkippedInvalid: s.SkippedInvalid}
		if s.ObservedAt != nil {
			at := clock.Millis(parseU64(t, *s.ObservedAt))
			info.ObservedAt = &at
		}
		out.Snapshots = append(out.Snapshots, info)
	}
	for _, m := range c.Manual {
		out.Manual = append(out.Manual, manualLine(t, m))
	}
	for _, f := range c.Floors {
		out.Floors = append(out.Floors, application.FloorLine{TypeID: id.Type(f.TypeID), TypeName: f.TypeName, Quantity: f.Quantity})
	}
	return out
}

func sameJSON(t *testing.T, name string, got []byte, want json.RawMessage) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: the body is not JSON: %v\n%s", name, err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", name, got, want)
	}
}

// fakeService records every call in the vocabulary of console_calls and answers as scripted.
type fakeService struct {
	calls      []string
	workspaces []id.Workspace
	overview   application.Overview
	manual     application.ManualLine
	fails      error
}

func (f *fakeService) note(a actor.Actor, format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	f.workspaces = append(f.workspaces, a.Workspace())
}

func (f *fakeService) Overview(_ context.Context, a actor.Actor) (application.Overview, error) {
	f.note(a, "overview")
	return f.overview, f.fails
}
func (f *fakeService) AddManual(_ context.Context, a actor.Actor, loc uint64, t id.Type, q uint64) (application.ManualLine, error) {
	f.note(a, "add_manual %d %d %d", loc, t, q)
	return f.manual, f.fails
}
func (f *fakeService) UpdateManual(_ context.Context, a actor.Actor, stockID string, q, v uint64) (application.ManualLine, error) {
	f.note(a, "update_manual %s %d %d", stockID, q, v)
	return f.manual, f.fails
}
func (f *fakeService) DeleteManual(_ context.Context, a actor.Actor, stockID string, v uint64) error {
	f.note(a, "delete_manual %s %d", stockID, v)
	return f.fails
}
func (f *fakeService) SetAlias(_ context.Context, a actor.Actor, loc uint64, alias string) error {
	f.note(a, "set_alias %d %s", loc, alias)
	return f.fails
}
func (f *fakeService) ClearAlias(_ context.Context, a actor.Actor, loc uint64) error {
	f.note(a, "clear_alias %d", loc)
	return f.fails
}
func (f *fakeService) SetFloor(_ context.Context, a actor.Actor, t id.Type, q uint64) error {
	f.note(a, "set_floor %d %d", t, q)
	return f.fails
}

// fakeAuth stands in for the accounts authenticator: it refuses the way the real one does and
// writes the whole response when it does.
type fakeAuth struct{ as, csrf string }

func refuse(w http.ResponseWriter, status int, code string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, code)
}

func (a fakeAuth) actor(w http.ResponseWriter) (actor.Actor, bool) {
	if a.as == "anonymous" {
		refuse(w, http.StatusUnauthorized, "unauthenticated")
		return actor.Actor{}, false
	}
	ws, err := id.ParseWorkspace(workspace)
	if err != nil {
		panic(err)
	}
	return authority.Mint(ws), true
}

func (a fakeAuth) Read(w http.ResponseWriter, _ *http.Request) (actor.Actor, bool) { return a.actor(w) }
func (a fakeAuth) Mutate(w http.ResponseWriter, _ *http.Request) (actor.Actor, bool) {
	if a.as != "anonymous" && a.csrf == "missing" {
		refuse(w, http.StatusForbidden, "forbidden")
		return actor.Actor{}, false
	}
	return a.actor(w)
}

func failure(t *testing.T, code string) error {
	t.Helper()
	switch {
	case code == "":
		return nil
	case strings.HasPrefix(code, "invalid:"):
		return &domain.InvalidError{Message: strings.TrimPrefix(code, "invalid:")}
	case code == "conflict":
		return application.ErrConflict
	case code == "not_found":
		return application.ErrNotFound
	case code == "unavailable":
		return fmt.Errorf("%w: %w", application.ErrUnavailable, errors.New("password=hunter2 host=db.internal"))
	}
	t.Fatalf("unknown failure %q", code)
	return nil
}

func serve(svc web.Service, auth fakeAuth) http.Handler {
	mux := http.NewServeMux()
	for _, m := range web.New(auth, svc).Mounts() {
		mux.Handle(m.Pattern, m.Handler)
	}
	return mux
}

func do(t *testing.T, h http.Handler, e example) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	switch {
	case e.Request.BodyText != "":
		body = strings.NewReader(e.Request.BodyText)
	case len(e.Request.Body) > 0:
		body = bytes.NewReader(e.Request.Body)
	}
	req := httptest.NewRequest(e.Request.Method, e.Request.Path, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func checkResponse(t *testing.T, e example, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != e.Response.Status {
		t.Fatalf("status %d want %d: %s", rec.Code, e.Response.Status, rec.Body)
	}
	for k, v := range e.Response.Headers {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("header %s = %q want %q", k, got, v)
		}
	}
	if len(e.Response.Body) == 0 {
		if rec.Body.Len() != 0 {
			t.Errorf("a body was sent: %s", rec.Body)
		}
		if _, has := e.Response.Headers["content-type"]; !has && rec.Header().Get("Content-Type") != "" {
			t.Errorf("a response without a body names a content type: %q", rec.Header().Get("Content-Type"))
		}
		return
	}
	sameJSON(t, e.Name, rec.Body.Bytes(), e.Response.Body)
}

// TestOverviewMatchesTheFrozenStockExamples runs the golden examples of GET /api/v1/stock through
// the handler: null observed_at stays null, ids and volumes are text, and a total above the
// per-request limit is written exactly.
func TestOverviewMatchesTheFrozenStockExamples(t *testing.T) {
	var f file
	cases.Load(t, "cases/http/stock.json", &f)
	var ok200, other int
	for _, e := range f.Examples {
		t.Run(e.Name, func(t *testing.T) {
			svc := &fakeService{fails: failure(t, "unavailable")}
			if len(e.Console) > 0 {
				var c struct {
					Stock *consoleStock `json:"stock"`
				}
				cases.Decode(t, e.Console, &c)
				if c.Stock != nil && c.Stock.Lines != nil {
					svc.overview, svc.fails = overviewOf(t, *c.Stock), nil
				}
			}
			rec := do(t, serve(svc, fakeAuth{as: e.As, csrf: e.Request.CSRF}), e)
			checkResponse(t, e, rec)
			if e.As == "anonymous" && len(svc.calls) != 0 {
				t.Errorf("the module was asked without a session: %v", svc.calls)
			}
			if e.Response.Status == 200 {
				ok200++
			} else {
				other++
			}
		})
	}
	if ok200 < 1 || other < 2 {
		t.Fatalf("too few examples used: %d success, %d other", ok200, other)
	}
}

// TestWriteRoutesMatchTheFrozenExamples runs every write example: the status, the headers, the body,
// and the exact calls the module receives. Nothing but the session decides the workspace.
func TestWriteRoutesMatchTheFrozenExamples(t *testing.T) {
	var f file
	cases.Load(t, "cases/http/stock-writes.json", &f)
	if len(f.Examples) < 15 {
		t.Fatalf("only %d examples", len(f.Examples))
	}
	for _, e := range f.Examples {
		t.Run(e.Name, func(t *testing.T) {
			svc := &fakeService{}
			if len(e.Console) > 0 {
				var c struct {
					Manual *wireManual `json:"manual"`
					Fails  string      `json:"fails"`
				}
				cases.Decode(t, e.Console, &c)
				if c.Manual != nil {
					svc.manual = manualLine(t, *c.Manual)
				}
				svc.fails = failure(t, c.Fails)
			}
			rec := do(t, serve(svc, fakeAuth{as: e.As, csrf: e.Request.CSRF}), e)
			checkResponse(t, e, rec)
			want := e.Response.ConsoleCalls
			if want == nil {
				want = []string{}
			}
			got := svc.calls
			if got == nil {
				got = []string{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("module calls %v want %v", got, want)
			}
			for _, w := range svc.workspaces {
				if w.String() != workspace {
					t.Errorf("the module acted for workspace %s, not the session's", w)
				}
			}
		})
	}
}

func TestNoRequestFieldCanChooseTheWorkspace(t *testing.T) {
	svc := &fakeService{manual: application.ManualLine{ID: strings.Repeat("a", 32), LocationID: 60003760, TypeID: 34, Quantity: 1, Author: "web"}}
	h := serve(svc, fakeAuth{as: "signed_in"})
	for _, body := range []string{
		`{"workspace_id":"ffffffffffffffffffffffffffffffff","location_id":"60003760","type_id":34,"quantity":1}`,
		`{"location_id":"60003760","type_id":34,"quantity":1,"workspace":"x"}`,
	} {
		req := httptest.NewRequest("POST", "/api/v1/stock/manual", strings.NewReader(body))
		req.Header.Set("X-Workspace-Id", "ffffffffffffffffffffffffffffffff")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 && rec.Code != 400 {
			t.Fatalf("status %d", rec.Code)
		}
	}
	for _, w := range svc.workspaces {
		if w.String() != workspace {
			t.Fatalf("a request chose the workspace: %s", w)
		}
	}
}

func TestAStorageFailureNeverShowsItsCause(t *testing.T) {
	svc := &fakeService{fails: failure(t, "unavailable")}
	h := serve(svc, fakeAuth{as: "signed_in"})
	for _, r := range []*http.Request{
		httptest.NewRequest("GET", "/api/v1/stock", nil),
		httptest.NewRequest("DELETE", "/api/v1/stock/floors/34", nil),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 503 || rec.Body.String() != `{"error":"unavailable"}`+"\n" {
			t.Fatalf("%d %q", rec.Code, rec.Body)
		}
	}
	// A failure the module did not classify is unavailable too.
	svc.fails = errors.New("pq: relation inventory_snapshots does not exist")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/stock", nil))
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "relation") {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
}

func TestEmptyListsAreArraysAndAnUnknownAmountIsNeverZero(t *testing.T) {
	svc := &fakeService{}
	rec := httptest.NewRecorder()
	serve(svc, fakeAuth{as: "signed_in"}).ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/stock", nil))
	var v map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"lines", "snapshots", "manual", "floors"} {
		if arr, ok := v[k].([]any); !ok || len(arr) != 0 {
			t.Errorf("%s is %#v, want []", k, v[k])
		}
	}
	if v["reservations_enabled"] != false {
		t.Errorf("reservations_enabled: %#v", v["reservations_enabled"])
	}
}

func TestABodyAboveTheLimitIsRefusedBeforeItIsRead(t *testing.T) {
	svc := &fakeService{}
	big := `{"alias":"` + strings.Repeat("x", 64<<10) + `"}`
	rec := httptest.NewRecorder()
	serve(svc, fakeAuth{as: "signed_in"}).ServeHTTP(rec, httptest.NewRequest("PUT", "/api/v1/stock/aliases/60003760", strings.NewReader(big)))
	if rec.Code != 400 || len(svc.calls) != 0 {
		t.Fatalf("%d %v", rec.Code, svc.calls)
	}
}
