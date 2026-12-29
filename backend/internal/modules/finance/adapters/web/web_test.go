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
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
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

const (
	workspace = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	recordID  = "0123456789abcdef0123456789abcdef"
)

type call struct {
	name    string
	ws      string
	lot     application.LotRequest
	sale    application.SaleRequest
	transfr application.TransferRequest
	record  application.Record
	id      string
	text    string
	version uint64
}

type fakeSvc struct {
	overview application.Overview
	err      error
	calls    []call
}

func (f *fakeSvc) Overview(_ context.Context, a actor.Actor) (application.Overview, error) {
	f.calls = append(f.calls, call{name: "overview", ws: a.Workspace().String()})
	return f.overview, f.err
}
func (f *fakeSvc) AddLot(_ context.Context, a actor.Actor, r application.LotRequest) (string, error) {
	f.calls = append(f.calls, call{name: "add_lot", ws: a.Workspace().String(), lot: r})
	return recordID, f.err
}
func (f *fakeSvc) AddSale(_ context.Context, a actor.Actor, r application.SaleRequest) (string, error) {
	f.calls = append(f.calls, call{name: "add_sale", ws: a.Workspace().String(), sale: r})
	return recordID, f.err
}
func (f *fakeSvc) AddTransfer(_ context.Context, a actor.Actor, r application.TransferRequest) (string, error) {
	f.calls = append(f.calls, call{name: "add_transfer", ws: a.Workspace().String(), transfr: r})
	return recordID, f.err
}
func (f *fakeSvc) Classify(_ context.Context, a actor.Actor, rec application.Record, rid, category string, version uint64) error {
	f.calls = append(f.calls, call{name: "classify", ws: a.Workspace().String(), record: rec, id: rid, text: category, version: version})
	return f.err
}
func (f *fakeSvc) SetSaleFees(_ context.Context, a actor.Actor, rid, fees string, version uint64) error {
	f.calls = append(f.calls, call{name: "set_fees", ws: a.Workspace().String(), id: rid, text: fees, version: version})
	return f.err
}
func (f *fakeSvc) Delete(_ context.Context, a actor.Actor, rec application.Record, rid string) error {
	f.calls = append(f.calls, call{name: "delete", ws: a.Workspace().String(), record: rec, id: rid})
	return f.err
}

func newHandler(t *testing.T, svc *fakeSvc) http.Handler {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, svc).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, body string, signedIn, csrf bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if signedIn {
		r.Header.Set("X-Test-Workspace", workspace)
	}
	if csrf {
		r.Header.Set("X-Test-Csrf", "ok")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func mutate(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return do(h, method, path, body, true, true)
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

func ptr[T any](v T) *T { return &v }

func compact(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %v: %s", err, s)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestTheOverviewIsTextEncodedWithNullsAndEmptyListsAndNoCaching(t *testing.T) {
	reason := "fees_unreconciled"
	char := "2112625428"
	svc := &fakeSvc{overview: application.Overview{
		Sales: []application.SaleView{
			{ID: recordID, Origin: "manual", TypeID: 34, Quantity: 40, UnitPrice: 800, Gross: 32_000, Basis: 20_000, UnknownQuantity: 0,
				Status: "unresolved", Reason: &reason, Category: "gas", CharacterID: &char, SoldAt: 5, Version: 2},
			{ID: "ffffffffffffffffffffffffffffffff", Origin: "wallet", TypeID: 35, Quantity: 1, UnitPrice: 1, Gross: 1, Fees: ptr(int64(10)),
				Basis: 0, UnknownQuantity: 1, Status: "realized", Profit: ptr(int64(-9)), Category: "unclassified", SoldAt: 6, Version: 1},
		},
		Lots:                      []application.LotView{{ID: recordID, Origin: "manual", TypeID: 34, Quantity: 100, Remaining: 60, UnitCost: nil, Fees: 250, Category: "pi", AcquiredAt: 7, Version: 3}},
		Transfers:                 []application.TransferView{{ID: recordID, Kind: "goods", FromCharacter: "1", ToCharacter: "2", TypeID: ptr(uint32(34)), Quantity: ptr(uint64(60)), MovedAt: 8}},
		Sources:                   []application.WalletSourceView{{CharacterID: "1", CommittedAt: 9, ObservedAt: nil, SkippedInvalid: 2, SkippedOther: 3}},
		RealizedTotal:             -9,
		UnresolvedGross:           32_000,
		UnresolvedSales:           1,
		UnsoldCost:                30_000,
		UnsoldCostUnknownQuantity: 40,
		ImportsEnabled:            true,
	}}
	rec := do(newHandler(t, svc), http.MethodGet, "/api/v1/finance", "", true, false)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	want := `{"sales":[
{"id":"` + recordID + `","origin":"manual","type_id":34,"quantity":"40","unit_price":"800","gross":"32000","fees":null,"basis":"20000","unknown_quantity":"0","status":"unresolved","reason":"fees_unreconciled","profit":null,"category":"gas","character_id":"2112625428","sold_at_unix_ms":"5","version":2},
{"id":"ffffffffffffffffffffffffffffffff","origin":"wallet","type_id":35,"quantity":"1","unit_price":"1","gross":"1","fees":"10","basis":"0","unknown_quantity":"1","status":"realized","reason":null,"profit":"-9","category":"unclassified","character_id":null,"sold_at_unix_ms":"6","version":1}],
"lots":[{"id":"` + recordID + `","origin":"manual","type_id":34,"quantity":"100","remaining":"60","unit_cost":null,"fees":"250","category":"pi","character_id":null,"acquired_at_unix_ms":"7","version":3}],
"transfers":[{"id":"` + recordID + `","kind":"goods","from_character":"1","to_character":"2","type_id":34,"quantity":"60","amount":null,"moved_at_unix_ms":"8"}],
"sources":[{"character_id":"1","committed_at_unix_ms":"9","observed_at_unix_ms":null,"skipped_invalid":2,"skipped_other":3}],
"realized_total":"-9","unresolved_gross":"32000","unresolved_sales":1,"unsold_cost":"30000","unsold_cost_unknown_quantity":"40","imports_enabled":true}`
	if got, wantCompact := compact(t, rec.Body.String()), compact(t, want); got != wantCompact {
		t.Errorf("overview:\n got  %s\n want %s", got, wantCompact)
	}
	empty := &fakeSvc{}
	rec = do(newHandler(t, empty), http.MethodGet, "/api/v1/finance", "", true, false)
	for _, key := range []string{`"sales":[]`, `"lots":[]`, `"transfers":[]`, `"sources":[]`} {
		if !strings.Contains(rec.Body.String(), key) {
			t.Errorf("an empty overview lacks %s: %s", key, rec.Body)
		}
	}
}

func TestNothingReachesTheServiceWithoutASessionAndAMutationNeedsTheAntiForgeryProof(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	body := `{"type_id":34,"quantity":1}`
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"read, no session":     do(h, http.MethodGet, "/api/v1/finance", "", false, false),
		"add lot, no session":  do(h, http.MethodPost, "/api/v1/finance/lots", body, false, true),
		"add lot, no csrf":     do(h, http.MethodPost, "/api/v1/finance/lots", body, true, false),
		"delete, no session":   do(h, http.MethodDelete, "/api/v1/finance/sales/"+recordID, "", false, true),
		"delete, no csrf":      do(h, http.MethodDelete, "/api/v1/finance/sales/"+recordID, "", true, false),
		"category, no csrf":    do(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/category", `{"category":"gas","version":1}`, true, false),
		"fees, no csrf":        do(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/fees", `{"fees":"1","version":1}`, true, false),
		"a bad id, no session": do(h, http.MethodDelete, "/api/v1/finance/sales/nonsense", "", false, true),
	} {
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 401 or 403", name, rec.Code)
		}
	}
	if len(svc.calls) != 0 {
		t.Errorf("the service was called without authentication: %+v", svc.calls)
	}
}

func TestAPurchaseIsReadFromTextEncodedFieldsWithDefaults(t *testing.T) {
	svc := &fakeSvc{}
	rec := mutate(newHandler(t, svc), http.MethodPost, "/api/v1/finance/lots",
		`{"type_id":34,"quantity":100,"unit_cost":"5.25","character_id":"2112625428","location_id":"60003760","acquired_at_unix_ms":"1700000000000"}`)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"id":"`+recordID+`"}` {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(svc.calls) != 1 {
		t.Fatalf("calls = %+v", svc.calls)
	}
	c := svc.calls[0]
	l := c.lot
	if c.name != "add_lot" || c.ws != workspace || l.TypeID != 34 || l.Quantity != 100 || l.UnitCost == nil || *l.UnitCost != "5.25" ||
		l.Fees != "0" || l.Category != "unclassified" || l.Note != "" ||
		l.CharacterID == nil || *l.CharacterID != 2112625428 || l.LocationID == nil || *l.LocationID != 60003760 ||
		l.AcquiredAt == nil || *l.AcquiredAt != clock.Millis(1_700_000_000_000) {
		t.Errorf("call = %+v", c)
	}
	// A body that names nothing optional leaves it unset.
	svc.calls = nil
	if rec := mutate(newHandler(t, svc), http.MethodPost, "/api/v1/finance/lots", `{"type_id":34,"quantity":1,"unit_cost":null}`); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	l = svc.calls[0].lot
	if l.UnitCost != nil || l.CharacterID != nil || l.LocationID != nil || l.AcquiredAt != nil {
		t.Errorf("optional fields were invented: %+v", l)
	}
}

func TestASaleAndATransferAreReadTheSameWay(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	if rec := mutate(h, http.MethodPost, "/api/v1/finance/sales",
		`{"type_id":34,"quantity":40,"unit_price":"8","fees":"3.20","category":"gas","note":"n","sold_at_unix_ms":"5"}`); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s := svc.calls[0].sale
	if s.UnitPrice != "8" || s.Fees == nil || *s.Fees != "3.20" || s.Category != "gas" || s.Note != "n" || s.SoldAt == nil || *s.SoldAt != 5 {
		t.Errorf("sale = %+v", s)
	}
	if rec := mutate(h, http.MethodPost, "/api/v1/finance/sales", `{"type_id":34,"quantity":1,"unit_price":"8"}`); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if s := svc.calls[1].sale; s.Fees != nil || s.Category != "unclassified" {
		t.Errorf("a sale without fees = %+v", s)
	}
	if rec := mutate(h, http.MethodPost, "/api/v1/finance/transfers",
		`{"kind":"goods","from_character":"1","to_character":"2","type_id":34,"quantity":60,"moved_at_unix_ms":"9","note":"x"}`); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	tr := svc.calls[2].transfr
	if tr.Kind != "goods" || tr.FromCharacter != 1 || tr.ToCharacter != 2 || tr.TypeID == nil || *tr.TypeID != 34 ||
		tr.Quantity == nil || *tr.Quantity != 60 || tr.Amount != nil || tr.MovedAt == nil || *tr.MovedAt != 9 || tr.Note != "x" {
		t.Errorf("transfer = %+v", tr)
	}
}

func TestABodyThatIsNotExactlyTheDocumentedShapeIsABadRequest(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	for name, tc := range map[string]struct{ path, body string }{
		"an unknown field":          {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"owner":"x"}`},
		"no type":                   {"/api/v1/finance/lots", `{"quantity":1}`},
		"quantity as text":          {"/api/v1/finance/lots", `{"type_id":34,"quantity":"1"}`},
		"negative quantity":         {"/api/v1/finance/lots", `{"type_id":34,"quantity":-1}`},
		"fractional quantity":       {"/api/v1/finance/lots", `{"type_id":34,"quantity":1.5}`},
		"null fees":                 {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"fees":null}`},
		"null category":             {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"category":null}`},
		"a character that is no id": {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"character_id":"abc"}`},
		"a time that is no number":  {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"acquired_at_unix_ms":"soon"}`},
		"a number for a text field": {"/api/v1/finance/lots", `{"type_id":34,"quantity":1,"character_id":5}`},
		"not JSON":                  {"/api/v1/finance/sales", `nope`},
		"empty body":                {"/api/v1/finance/sales", ``},
		"a sale without a price":    {"/api/v1/finance/sales", `{"type_id":34,"quantity":1}`},
		"a transfer without kind":   {"/api/v1/finance/transfers", `{"from_character":"1","to_character":"2"}`},
		"a transfer from a number":  {"/api/v1/finance/transfers", `{"kind":"isk","from_character":1,"to_character":"2"}`},
		"trailing data":             {"/api/v1/finance/lots", `{"type_id":34,"quantity":1} {}`},
	} {
		rec := mutate(h, http.MethodPost, tc.path, tc.body)
		if code, _ := errorOf(t, rec); rec.Code != http.StatusBadRequest || code != "bad_request" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(svc.calls) != 0 {
		t.Errorf("a malformed body reached the service: %+v", svc.calls)
	}
}

func TestAnOversizedBodyIsRefusedBeforeItIsRead(t *testing.T) {
	svc := &fakeSvc{}
	huge := `{"type_id":34,"quantity":1,"note":"` + strings.Repeat("x", 200_000) + `"}`
	rec := mutate(newHandler(t, svc), http.MethodPost, "/api/v1/finance/lots", huge)
	if code, _ := errorOf(t, rec); rec.Code != http.StatusBadRequest || code != "bad_request" || len(svc.calls) != 0 {
		t.Errorf("%d %s, calls %d", rec.Code, rec.Body, len(svc.calls))
	}
}

func TestEveryFailureIsOneOfTheDocumentedAnswersAndNeverCarriesTheCause(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		msg    string
	}{
		"invalid":     {application.Invalid("Enter a quantity of at least 1."), 400, "rejected", "Enter a quantity of at least 1."},
		"not found":   {application.ErrNotFound, 404, "not_found", ""},
		"conflict":    {application.ErrConflict, 409, "conflict", ""},
		"unavailable": {application.ErrUnavailable, 503, "unavailable", ""},
		"unexpected":  {errors.New("pq: password=hunter2 host=db.internal"), 503, "unavailable", ""},
	} {
		svc := &fakeSvc{err: tc.err}
		h := newHandler(t, svc)
		for route, rec := range map[string]*httptest.ResponseRecorder{
			"overview":  do(h, http.MethodGet, "/api/v1/finance", "", true, false),
			"add lot":   mutate(h, http.MethodPost, "/api/v1/finance/lots", `{"type_id":34,"quantity":1}`),
			"add sale":  mutate(h, http.MethodPost, "/api/v1/finance/sales", `{"type_id":34,"quantity":1,"unit_price":"1"}`),
			"classify":  mutate(h, http.MethodPut, "/api/v1/finance/lots/"+recordID+"/category", `{"category":"gas","version":1}`),
			"set fees":  mutate(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/fees", `{"fees":"1","version":1}`),
			"delete":    mutate(h, http.MethodDelete, "/api/v1/finance/transfers/"+recordID, ""),
			"transfers": mutate(h, http.MethodPost, "/api/v1/finance/transfers", `{"kind":"isk","from_character":"1","to_character":"2","amount":"1"}`),
		} {
			code, msg := errorOf(t, rec)
			if rec.Code != tc.status || code != tc.code || msg != tc.msg {
				t.Errorf("%s / %s: %d %s", name, route, rec.Code, rec.Body)
			}
			if strings.Contains(rec.Body.String(), "hunter2") || strings.Contains(rec.Body.String(), "db.internal") {
				t.Errorf("%s / %s leaks the cause: %s", name, route, rec.Body)
			}
		}
	}
}

func TestRecordRoutesCheckTheKindAndTheIdBeforeTheServiceSeesThem(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"delete, a short id":      mutate(h, http.MethodDelete, "/api/v1/finance/sales/abc", ""),
		"delete, an upper id":     mutate(h, http.MethodDelete, "/api/v1/finance/sales/"+strings.ToUpper(recordID), ""),
		"delete, an unknown kind": mutate(h, http.MethodDelete, "/api/v1/finance/orders/"+recordID, ""),
		"category, a short id":    mutate(h, http.MethodPut, "/api/v1/finance/sales/abc/category", `{"category":"gas","version":1}`),
		"category, a bad kind":    mutate(h, http.MethodPut, "/api/v1/finance/orders/"+recordID+"/category", `{"category":"gas","version":1}`),
		"fees, a short id":        mutate(h, http.MethodPut, "/api/v1/finance/sales/abc/fees", `{"fees":"1","version":1}`),
	} {
		if code, _ := errorOf(t, rec); rec.Code != http.StatusNotFound || code != "not_found" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(svc.calls) != 0 {
		t.Errorf("a bad id reached the service: %+v", svc.calls)
	}
}

func TestEditsPassTheRecordTheVersionAndTheText(t *testing.T) {
	svc := &fakeSvc{}
	h := newHandler(t, svc)
	if rec := mutate(h, http.MethodPut, "/api/v1/finance/lots/"+recordID+"/category", `{"category":"hauling","version":4}`); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("classify: %d %s", rec.Code, rec.Body)
	}
	if rec := mutate(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/category", `{"category":"gas","version":5}`); rec.Code != 204 {
		t.Fatalf("classify sale: %d %s", rec.Code, rec.Body)
	}
	if rec := mutate(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/fees", `{"fees":"3.20","version":6}`); rec.Code != 204 {
		t.Fatalf("fees: %d %s", rec.Code, rec.Body)
	}
	for _, kind := range []string{"lots", "sales", "transfers"} {
		if rec := mutate(h, http.MethodDelete, "/api/v1/finance/"+kind+"/"+recordID, ""); rec.Code != 204 {
			t.Fatalf("delete %s: %d %s", kind, rec.Code, rec.Body)
		}
	}
	want := []call{
		{name: "classify", ws: workspace, record: application.LotRecord, id: recordID, text: "hauling", version: 4},
		{name: "classify", ws: workspace, record: application.SaleRecord, id: recordID, text: "gas", version: 5},
		{name: "set_fees", ws: workspace, id: recordID, text: "3.20", version: 6},
		{name: "delete", ws: workspace, record: application.LotRecord, id: recordID},
		{name: "delete", ws: workspace, record: application.SaleRecord, id: recordID},
		{name: "delete", ws: workspace, record: application.TransferRecord, id: recordID},
	}
	if len(svc.calls) != len(want) {
		t.Fatalf("calls = %+v", svc.calls)
	}
	for i, w := range want {
		if svc.calls[i].name != w.name || svc.calls[i].ws != w.ws || svc.calls[i].record != w.record || svc.calls[i].id != w.id ||
			svc.calls[i].text != w.text || svc.calls[i].version != w.version {
			t.Errorf("call %d = %+v, want %+v", i, svc.calls[i], w)
		}
	}
	for name, body := range map[string]string{
		"a version as text":  `{"category":"gas","version":"1"}`,
		"no version":         `{"category":"gas"}`,
		"an unknown field":   `{"category":"gas","version":1,"x":1}`,
		"a negative version": `{"category":"gas","version":-1}`,
	} {
		if rec := mutate(h, http.MethodPut, "/api/v1/finance/sales/"+recordID+"/category", body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
