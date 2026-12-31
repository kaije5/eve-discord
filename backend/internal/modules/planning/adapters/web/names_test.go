package web_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// names answers from small maps and records what it was asked.
type names struct {
	types    map[id.Type]string
	stations map[uint64]string
	regions  map[id.Region]string
	hits     []web.NameHit
	err      error
	asked    []string
}

func (n *names) TypeNames(_ context.Context, ids []id.Type) (map[id.Type]string, error) {
	n.asked = append(n.asked, "types")
	out := map[id.Type]string{}
	for _, i := range ids {
		if s, ok := n.types[i]; ok {
			out[i] = s
		}
	}
	return out, n.err
}

func (n *names) StationNames(_ context.Context, ids []uint64) (map[uint64]string, error) {
	n.asked = append(n.asked, "stations")
	out := map[uint64]string{}
	for _, i := range ids {
		if s, ok := n.stations[i]; ok {
			out[i] = s
		}
	}
	return out, n.err
}

func (n *names) RegionNames(_ context.Context, ids []id.Region) (map[id.Region]string, error) {
	n.asked = append(n.asked, "regions")
	out := map[id.Region]string{}
	for _, i := range ids {
		if s, ok := n.regions[i]; ok {
			out[i] = s
		}
	}
	return out, n.err
}

func (n *names) SearchItems(_ context.Context, text string, limit int) ([]web.NameHit, error) {
	n.asked = append(n.asked, "items:"+text+":"+string(rune('0'+limit/10))+string(rune('0'+limit%10)))
	return n.hits, n.err
}

func (n *names) SearchStations(_ context.Context, text string, limit int) ([]web.NameHit, error) {
	n.asked = append(n.asked, "stations:"+text+":"+string(rune('0'+limit/10))+string(rune('0'+limit%10)))
	return n.hits, n.err
}

func sendNames(t *testing.T, n *names, path, ws string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, &trees{}).WithNames(n).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestNamesAnswerEachIdWithItsNameOrNullAndNeverAnError(t *testing.T) {
	n := &names{
		types:    map[id.Type]string{34: "Tritanium"},
		stations: map[uint64]string{60003760: "Jita IV - Moon 4 - Caldari Navy Assembly Plant"},
		regions:  map[id.Region]string{10000002: "The Forge"},
	}
	w := sendNames(t, n, "/api/v1/planning/names?types=34,35&stations=60003760,1000000000001&regions=10000002,7", id.Random{}.Hex())
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want := map[string]any{
		"types":    map[string]any{"34": "Tritanium", "35": nil},
		"stations": map[string]any{"60003760": "Jita IV - Moon 4 - Caldari Navy Assembly Plant", "1000000000001": nil},
		"regions":  map[string]any{"10000002": "The Forge", "7": nil},
	}
	if got := decode(t, w); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if h := w.Header().Get("Cache-Control"); h != "no-store" {
		t.Fatalf("cache control %q", h)
	}
}

func TestNamesWithNothingAskedAreEmptyAndAskNobody(t *testing.T) {
	n := &names{}
	w := sendNames(t, n, "/api/v1/planning/names", id.Random{}.Hex())
	want := map[string]any{"types": map[string]any{}, "stations": map[string]any{}, "regions": map[string]any{}}
	if w.Code != 200 || !reflect.DeepEqual(decode(t, w), want) || len(n.asked) != 0 {
		t.Fatalf("%d %s asked %v", w.Code, w.Body, n.asked)
	}
}

func TestNamesAskForEachIdOnceAndRefuseMoreThanTheBound(t *testing.T) {
	n := &names{}
	if w := sendNames(t, n, "/api/v1/planning/names?types=34,34,34", id.Random{}.Hex()); w.Code != 200 || len(decode(t, w)["types"].(map[string]any)) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	ids := make([]string, 0, 101)
	for i := 1; i <= 101; i++ {
		ids = append(ids, strconv.Itoa(1000+i))
	}
	n = &names{}
	w := sendNames(t, n, "/api/v1/planning/names?types="+strings.Join(ids[:100], ",")+"&stations="+ids[100], id.Random{}.Hex())
	if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(n.asked) != 0 {
		t.Fatalf("101 ids: %d %s asked %v", w.Code, w.Body, n.asked)
	}
	n = &names{}
	if w := sendNames(t, n, "/api/v1/planning/names?types="+strings.Join(ids[:100], ","), id.Random{}.Hex()); w.Code != 200 {
		t.Fatalf("100 ids: %d %s", w.Code, w.Body)
	}
}

func TestNamesRefuseAnIdThatIsNotADecimalOrDoesNotFit(t *testing.T) {
	for _, q := range []string{
		"types=abc", "types=-1", "types=01", "types=4294967296", "types=34,,35", "types=", "types=%2034",
		"regions=4294967296", "stations=18446744073709551616", "stations=1.5",
	} {
		n := &names{}
		w := sendNames(t, n, "/api/v1/planning/names?"+q, id.Random{}.Hex())
		if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(n.asked) != 0 {
			t.Fatalf("%q: %d %s asked %v", q, w.Code, w.Body, n.asked)
		}
	}
}

func TestSearchAnswersHitsWithTextIdsAndPassesTheTextAndLimit(t *testing.T) {
	n := &names{hits: []web.NameHit{{ID: 60003760, Name: "Jita IV - Moon 4"}, {ID: 60003761, Name: "Jita IV - Moon 5"}}}
	w := sendNames(t, n, "/api/v1/planning/names/search?kind=station&q=jita&limit=7", id.Random{}.Hex())
	want := map[string]any{"hits": []any{
		map[string]any{"id": "60003760", "name": "Jita IV - Moon 4"},
		map[string]any{"id": "60003761", "name": "Jita IV - Moon 5"},
	}}
	if w.Code != 200 || !reflect.DeepEqual(decode(t, w), want) || !reflect.DeepEqual(n.asked, []string{"stations:jita:07"}) {
		t.Fatalf("%d %s asked %v", w.Code, w.Body, n.asked)
	}
	n = &names{hits: []web.NameHit{{ID: 34, Name: "Tritanium"}}}
	w = sendNames(t, n, "/api/v1/planning/names/search?kind=type&q=%20trit%20", id.Random{}.Hex())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"34"`) || !reflect.DeepEqual(n.asked, []string{"items:trit:10"}) {
		t.Fatalf("%d %s asked %v", w.Code, w.Body, n.asked)
	}
}

func TestSearchWithNoHitsIsAnEmptyListAndWithNoTextAsksNobody(t *testing.T) {
	n := &names{}
	if w := sendNames(t, n, "/api/v1/planning/names/search?kind=station&q=zzz", id.Random{}.Hex()); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"hits":[]}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	n = &names{}
	if w := sendNames(t, n, "/api/v1/planning/names/search?kind=station&q=%20%20", id.Random{}.Hex()); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"hits":[]}` || len(n.asked) != 0 {
		t.Fatalf("%d %s asked %v", w.Code, w.Body, n.asked)
	}
}

func TestSearchRefusesWhatIsNotExactlyRight(t *testing.T) {
	long := strings.Repeat("a", 65)
	for _, q := range []string{"", "q=x", "kind=region&q=x", "kind=station", "kind=station&q=" + long, "kind=station&q=x&limit=0", "kind=station&q=x&limit=26", "kind=station&q=x&limit=ten"} {
		n := &names{}
		w := sendNames(t, n, "/api/v1/planning/names/search?"+q, id.Random{}.Hex())
		if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(n.asked) != 0 {
			t.Fatalf("%q: %d %s asked %v", q, w.Code, w.Body, n.asked)
		}
	}
}

func TestNameFailuresAreUnavailableAndNeverShowTheCause(t *testing.T) {
	for _, path := range []string{
		"/api/v1/planning/names?types=34",
		"/api/v1/planning/names?stations=1",
		"/api/v1/planning/names?regions=1",
		"/api/v1/planning/names/search?kind=type&q=x",
		"/api/v1/planning/names/search?kind=station&q=x",
	} {
		n := &names{err: errors.New("pq: relation market_data_types missing")}
		w := sendNames(t, n, path, id.Random{}.Hex())
		if w.Code != 503 || decode(t, w)["error"] != "unavailable" || strings.Contains(w.Body.String(), "pq:") || strings.Contains(w.Body.String(), "market_data") {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestNamesNeedASessionAndNoTokenForARead(t *testing.T) {
	for _, path := range []string{"/api/v1/planning/names?types=34", "/api/v1/planning/names/search?kind=type&q=x"} {
		n := &names{}
		if w := sendNames(t, n, path, ""); w.Code != 401 || len(n.asked) != 0 {
			t.Fatalf("%s without a session: %d asked %v", path, w.Code, n.asked)
		}
	}
}

func TestWithoutANamesSourceTheNameRoutesAreNotMounted(t *testing.T) {
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, &trees{}).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/planning/names?types=34", nil)
	r.Header.Set("X-Test-Workspace", id.Random{}.Hex())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
