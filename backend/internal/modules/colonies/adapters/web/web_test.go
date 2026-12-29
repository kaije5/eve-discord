package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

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
	o   application.Overview
	err error
	// seen is the workspace of the last call.
	seen id.Workspace
}

func (c *console) Overview(_ context.Context, a actor.Actor) (application.Overview, error) {
	c.seen = a.Workspace()
	return c.o, c.err
}

func get(t *testing.T, c *console, ws string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/colonies", nil)
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sample() application.Overview {
	expiry := clock.Millis(1_800_000_000_000)
	return application.Overview{
		Colonies: []application.ColonyView{{
			Character: id.NewCharacter(2_112_625_428), PlanetID: 40_000_001, PlanetType: "barren", LastUpdate: 1, ObservedAt: 2,
			Pins:  []application.PinView{{PinID: 9_000_000_000_001, Type: 2848, Expiry: &expiry}, {PinID: 2, Type: 2473}},
			Flags: []colonies.Flag{{Kind: colonies.UnroutedExtractor}, colonies.MissingInput(9)},
			Expected: []colonies.ExpectedLine{{Character: id.NewCharacter(2_112_625_428), PlanetID: 40_000_001, PinID: 1, Type: 2268,
				Kind: colonies.Extraction, Quantity: colonies.Assumed(6000), Until: &expiry}},
		}},
		Pickups: []application.PickupView{{ID: strings.Repeat("a", 32), Character: id.NewCharacter(2_112_625_428), PlanetID: 40_000_001,
			Type: 2268, Proposed: colonies.Unknown(), State: application.Proposed, ProposedAt: 3}},
	}
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return out
}

func TestColoniesShowExpiryFlagsAndUnknownQuantitiesWithoutInventingZero(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &console{o: sample()}
	w := get(t, c, ws)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if c.seen.String() != ws {
		t.Fatal("the workspace is the session's")
	}
	body := decode(t, w)
	colony := body["colonies"].([]any)[0].(map[string]any)
	for k, want := range map[string]string{"character_id": "2112625428", "planet_id": "40000001", "planet_type": "barren",
		"last_update_unix_ms": "1", "observed_at_unix_ms": "2"} {
		if colony[k] != want {
			t.Errorf("%s = %v, want %s", k, colony[k], want)
		}
	}
	pins := colony["pins"].([]any)
	first := pins[0].(map[string]any)
	if first["pin_id"] != "9000000000001" || first["expiry_unix_ms"] != "1800000000000" || first["type_id"] != float64(2848) {
		t.Fatalf("pin %v", first)
	}
	if pins[1].(map[string]any)["expiry_unix_ms"] != nil {
		t.Fatal("a pin without an expiry shows null")
	}
	flags := colony["flags"].([]any)
	if flags[0].(map[string]any)["kind"] != "unrouted_extractor" || flags[1].(map[string]any)["kind"] != "missing_input" || flags[1].(map[string]any)["type_id"] != float64(9) {
		t.Fatalf("flags %v", flags)
	}
	if _, has := flags[0].(map[string]any)["type_id"]; has {
		t.Fatal("only a missing input names a type")
	}
	exp := colony["expected"].([]any)[0].(map[string]any)
	if exp["kind"] != "extraction" || exp["amount"] != "6000" || exp["basis"] != "assumed" || exp["until_unix_ms"] != "1800000000000" || exp["pin_id"] != "1" {
		t.Fatalf("expected %v", exp)
	}
	pickup := body["pickups"].([]any)[0].(map[string]any)
	if pickup["proposed_amount"] != nil || pickup["proposed_basis"] != "unknown" || pickup["state"] != "proposed" ||
		pickup["collected"] != nil || pickup["confirmed_at_unix_ms"] != nil || pickup["proposed_at_unix_ms"] != "3" {
		t.Fatalf("pickup %v", pickup)
	}
}

func TestEmptyListsAreEmptyArraysNotNull(t *testing.T) {
	w := get(t, &console{}, id.Random{}.Hex())
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"colonies":[],"pickups":[]}` {
		t.Fatalf("%s", got)
	}
}

func TestAnUnauthenticatedRequestNeverReachesTheConsole(t *testing.T) {
	c := &console{}
	if w := get(t, c, ""); w.Code != http.StatusUnauthorized || !c.seen.IsZero() {
		t.Fatalf("%d seen=%v", w.Code, c.seen)
	}
}

func TestErrorsMapToTheDocumentedAnswersAndLeakNoCause(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{colonies.ErrDisabled, 404, "not_found"},
		{colonies.ErrNotFound, 404, "not_found"},
		{colonies.ErrInvalid, 400, "bad_request"},
		{colonies.ErrWrongState, 409, "conflict"},
		{colonies.ErrConflict, 409, "conflict"},
		{colonies.ErrUnavailable, 503, "unavailable"},
		{errors.New("pq: relation colonies_layouts is gone, host db.internal"), 503, "unavailable"},
	}
	for _, c := range cases {
		w := get(t, &console{err: c.err}, id.Random{}.Hex())
		if w.Code != c.status || strings.TrimSpace(w.Body.String()) != `{"error":"`+c.code+`"}` {
			t.Errorf("%v: %d %s", c.err, w.Code, w.Body)
		}
	}
}

func TestEncodeUsesStringsForEveryWideNumber(t *testing.T) {
	b, err := json.Marshal(web.Encode(sample()))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"character_id":"2112625428"`, `"planet_id":"40000001"`, `"pin_id":"9000000000001"`, `"amount":"6000"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
}

// frozenOverview is the overview behind the first golden example: a forecast that is assumed, an
// unknown quantity that is null, a pickup waiting and a pickup collected.
func frozenOverview() application.Overview {
	expiry := clock.Millis(1_800_000_000_000)
	collected, confirmedAt := uint64(80), clock.Millis(5)
	ch := id.NewCharacter(2_112_625_428)
	return application.Overview{
		Colonies: []application.ColonyView{{
			Character: ch, PlanetID: 40_000_001, PlanetType: "barren", LastUpdate: 1, ObservedAt: 2,
			Pins:  []application.PinView{{PinID: 9_000_000_000_001, Type: 2848, Expiry: &expiry}, {PinID: 2, Type: 2473}},
			Flags: []colonies.Flag{{Kind: colonies.UnroutedExtractor}, colonies.MissingInput(9)},
			Expected: []colonies.ExpectedLine{
				{Character: ch, PlanetID: 40_000_001, PinID: 1, Type: 2268, Kind: colonies.Extraction, Quantity: colonies.Assumed(6000), Until: &expiry},
				{Character: ch, PlanetID: 40_000_001, PinID: 3, Type: 2270, Kind: colonies.Production, Quantity: colonies.Unknown()},
			},
		}},
		Pickups: []application.PickupView{
			{ID: strings.Repeat("a", 32), Character: ch, PlanetID: 40_000_001, Type: 2268, Proposed: colonies.Unknown(), State: application.Proposed, ProposedAt: 3},
			{ID: strings.Repeat("b", 32), Character: ch, PlanetID: 40_000_001, Type: 2268, Proposed: colonies.Assumed(90), Collected: &collected,
				State: application.Confirmed, ProposedAt: 4, ConfirmedAt: &confirmedAt},
		},
	}
}

type goldenFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Examples   []struct {
		Name     string          `json:"name"`
		As       string          `json:"as"`
		Note     string          `json:"note"`
		Request  json.RawMessage `json:"request"`
		Response struct {
			Status  int               `json:"status"`
			Headers map[string]string `json:"headers"`
			Body    json.RawMessage   `json:"body"`
		} `json:"response"`
	} `json:"examples"`
}

// TestHandlerAnswersTheFrozenColoniesExamples replays contracts/cases/http/colonies.json: the
// status, the headers and the body of every example.
func TestHandlerAnswersTheFrozenColoniesExamples(t *testing.T) {
	var f goldenFile
	cases.Load(t, "cases/http/colonies.json", &f)
	if len(f.Examples) < 5 {
		t.Fatalf("only %d examples", len(f.Examples))
	}
	for _, e := range f.Examples {
		t.Run(e.Name, func(t *testing.T) {
			c := &console{}
			ws := id.Random{}.Hex()
			switch {
			case e.As == "anonymous":
				ws = ""
			case e.Response.Status == 404:
				c.err = colonies.ErrDisabled
			case e.Response.Status == 503:
				c.err = colonies.ErrUnavailable
			case strings.Contains(e.Name, "nothing_to_show"):
				// an empty overview
			default:
				c.o = frozenOverview()
			}
			w := get(t, c, ws)
			if w.Code != e.Response.Status {
				t.Fatalf("status %d, want %d: %s", w.Code, e.Response.Status, w.Body)
			}
			if e.As != "anonymous" {
				for k, want := range e.Response.Headers {
					if got := w.Header().Get(k); got != want {
						t.Errorf("header %s = %q, want %q", k, got, want)
					}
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
		})
	}
}
