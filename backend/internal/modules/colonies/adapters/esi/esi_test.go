package esi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	coloniesesi "github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/esi"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	character = 2_112_625_428
	bearer    = "tok-secret-123"
)

const list = `[
 {"planet_id":40000001,"planet_type":"barren","solar_system_id":30000001,"upgrade_level":4,"num_pins":3,"owner_id":1,"last_update":"2026-12-22T10:00:00Z"},
 {"planet_id":40000002,"planet_type":"lava","solar_system_id":30000001,"upgrade_level":3,"num_pins":1,"owner_id":1,"last_update":"2026-12-22T09:00:00Z"}]`

const layout1 = `{"links":[],"pins":[
 {"pin_id":1,"type_id":2848,"latitude":0.1,"longitude":0.2,
  "install_time":"2026-12-21T10:00:00Z","expiry_time":"2026-12-23T10:00:00Z",
  "extractor_details":{"cycle_time":1800,"head_count":4,"product_type_id":2268,"qty_per_cycle":100,"heads":[]}},
 {"pin_id":2,"type_id":2473,"contents":[{"type_id":2268,"amount":300}]},
 {"pin_id":3,"type_id":2470,"factory_details":{"schematic_id":65},"contents":[]}],
 "routes":[{"route_id":10,"source_pin_id":1,"destination_pin_id":2,"content_type_id":2268,"quantity":100}]}`

const layout2 = `{"links":[],"pins":[{"pin_id":7,"type_id":2254}],"routes":[]}`

type rig struct {
	api  *coloniesesi.API
	mu   sync.Mutex
	auth []string
	// body maps a path to its response; a status other than 200 is in status.
	body   map[string]string
	status map[string]int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{body: map[string]string{}, status: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		body, status := r.body[req.URL.Path], r.status[req.URL.Path]
		r.mu.Unlock()
		if status == 0 {
			status = 200
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := esi.New(esi.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20}, clock.NewManual(clock.Millis(1_000_000)))
	if err != nil {
		t.Fatal(err)
	}
	r.api = coloniesesi.New(c)
	return r
}

func listPath() string               { return fmt.Sprintf("/characters/%d/planets/", character) }
func layoutPath(planet int) string   { return fmt.Sprintf("%s%d/", listPath(), planet) }
func (r *rig) set(path, body string) { r.body[path] = body }

func (r *rig) mountOK() {
	r.set(listPath(), list)
	r.set(layoutPath(40000001), layout1)
	r.set(layoutPath(40000002), layout2)
}

func (r *rig) fetch() ([]domain.Layout, error) {
	f, err := r.api.CharacterColonies(context.Background(), id.NewCharacter(character), secret.New(bearer))
	return f.Layouts, err
}

func TestListsPlanetsAndReadsEachLayout(t *testing.T) {
	r := newRig(t)
	r.mountOK()
	got, err := r.fetch()
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	first := got[0]
	if first.PlanetID != 40000001 || first.PlanetType != "barren" || first.UpgradeLevel != 4 || first.Character != id.NewCharacter(character) {
		t.Fatalf("summary %+v", first)
	}
	if first.LastUpdate != 1_797_933_600_000 {
		t.Fatalf("last update %d", first.LastUpdate)
	}
	ex := first.Pins[0]
	if ex.Role != domain.RoleExtractor || ex.Extractor.QtyPerCycle != 100 || ex.Extractor.Heads != 4 || *ex.Extractor.Product != 2268 {
		t.Fatalf("extractor %+v", ex)
	}
	if ex.Extractor.Expiry == nil || *ex.Extractor.Expiry != 1_798_020_000_000 || *ex.Extractor.Install != 1_797_847_200_000 {
		t.Fatalf("times %+v", ex.Extractor)
	}
	// No contents key: unobserved, not empty.
	if ex.Contents.Observed {
		t.Fatal("an absent contents key is unobserved")
	}
	if c := first.Pins[1].Contents; !c.Observed || len(c.Stacks) != 1 || c.Stacks[0] != (domain.Stack{Type: 2268, Amount: 300}) {
		t.Fatalf("storage %+v", c)
	}
	if f := first.Pins[2]; f.Role != domain.RoleFactory || f.Schematic == nil || *f.Schematic != 65 || !f.Contents.Observed || len(f.Contents.Stacks) != 0 {
		t.Fatalf("factory %+v", f)
	}
	if first.Routes[0].ContentType != 2268 || first.Routes[0].Quantity != 100 || len(got[1].Routes) != 0 {
		t.Fatalf("routes %+v", first.Routes)
	}
	for _, a := range r.auth {
		if a != "Bearer "+bearer {
			t.Fatalf("authorization %q", a)
		}
	}
}

func TestOneFailedLayoutDiscardsEverything(t *testing.T) {
	r := newRig(t)
	r.mountOK()
	r.status[layoutPath(40000002)] = 503
	got, err := r.fetch()
	if err == nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindServer {
		t.Fatalf("a server error, got %v", err)
	}
}

func TestALayoutWithoutPinsOrRoutesIsAProtocolError(t *testing.T) {
	for _, body := range []string{`{}`, `{"pins":[]}`, `{"routes":[]}`, `{"pins":null,"routes":[]}`, `[]`} {
		r := newRig(t)
		r.mountOK()
		r.set(layoutPath(40000002), body)
		_, err := r.fetch()
		if fault.CategoryOf(err) != fault.UpstreamProtocol {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestAnExplicitlyEmptyLayoutIsStillAnEmptyColony(t *testing.T) {
	r := newRig(t)
	r.set(listPath(), list)
	for _, p := range []int{40000001, 40000002} {
		r.set(layoutPath(p), `{"pins":[],"routes":[]}`)
	}
	got, err := r.fetch()
	if err != nil || len(got) != 2 || len(got[0].Pins) != 0 || len(got[1].Pins) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestANoColonyCharacterIsAnEmptyCompleteRead(t *testing.T) {
	r := newRig(t)
	r.set(listPath(), `[]`)
	got, err := r.fetch()
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("an empty read must be a result, not an error: %v %v", got, err)
	}
}

func TestMalformedListIsAProtocolError(t *testing.T) {
	r := newRig(t)
	r.set(listPath(), `{}`)
	if _, err := r.fetch(); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
}

func TestMoreColoniesThanACharacterCanOwnIsAProtocolError(t *testing.T) {
	r := newRig(t)
	var items []string
	for i := 1; i <= coloniesesi.MaxPlanets+1; i++ {
		items = append(items, fmt.Sprintf(`{"planet_id":%d,"planet_type":"lava","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"}`, 40000000+i))
	}
	r.set(listPath(), "["+strings.Join(items, ",")+"]")
	if _, err := r.fetch(); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
	if len(r.auth) != 1 {
		t.Fatal("no layout is fetched for an implausible list")
	}
}

func TestBadValuesAreProtocolErrors(t *testing.T) {
	one := `[{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"}]`
	empty := `{"pins":[],"routes":[]}`
	cases := map[string]struct{ list, layout string }{
		"bad layout timestamp": {one, `{"pins":[{"pin_id":7,"type_id":1,"expiry_time":"yesterday"}],"routes":[]}`},
		"bad list timestamp": {`[{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"soon"}]`,
			empty},
		"planet zero": {`[{"planet_id":0,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"}]`,
			empty},
		"upgrade above five": {`[{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":6,"last_update":"2026-12-22T10:00:00Z"}]`,
			empty},
		"duplicate planet": {`[{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"},
			{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"}]`, empty},
		"duplicate pin":    {one, `{"pins":[{"pin_id":7,"type_id":1},{"pin_id":7,"type_id":1}],"routes":[]}`},
		"duplicate route":  {one, `{"pins":[],"routes":[{"route_id":1,"source_pin_id":1,"destination_pin_id":2,"content_type_id":1,"quantity":1},{"route_id":1,"source_pin_id":1,"destination_pin_id":2,"content_type_id":1,"quantity":1}]}`},
		"amount too large": {one, `{"pins":[{"pin_id":7,"type_id":1,"contents":[{"type_id":1,"amount":18446744073709551615}]}],"routes":[]}`},
	}
	for name, c := range cases {
		r := newRig(t)
		r.set(listPath(), c.list)
		for _, p := range []int{40000001, 40000002} {
			r.set(layoutPath(p), c.layout)
		}
		if _, err := r.fetch(); fault.CategoryOf(err) != fault.UpstreamProtocol {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheBearerTokenIsNeverInAnError(t *testing.T) {
	r := newRig(t)
	r.status[listPath()] = 500
	_, err := r.fetch()
	if err == nil || strings.Contains(fmt.Sprintf("%v%+v", err, err), bearer) {
		t.Fatalf("%v", err)
	}
}

func TestUnauthorizedIsReportedAsSuch(t *testing.T) {
	r := newRig(t)
	r.status[listPath()] = 403
	_, err := r.fetch()
	if fault.CategoryOf(err) != fault.Authentication {
		t.Fatalf("%v", err)
	}
}

func TestAnExtractorWinsOverAFactoryAndMissingNumbersAreZero(t *testing.T) {
	r := newRig(t)
	r.set(listPath(), `[{"planet_id":40000001,"planet_type":"x","solar_system_id":1,"upgrade_level":1,"last_update":"2026-12-22T10:00:00Z"}]`)
	r.set(layoutPath(40000001), `{"pins":[{"pin_id":1,"type_id":1,"extractor_details":{},"factory_details":{"schematic_id":9}},
		{"pin_id":2,"type_id":1,"factory_details":{}}],"routes":[]}`)
	got, err := r.fetch()
	if err != nil {
		t.Fatal(err)
	}
	ex := got[0].Pins[0]
	if ex.Role != domain.RoleExtractor || ex.Extractor.CycleSecs != 0 || ex.Extractor.QtyPerCycle != 0 || ex.Extractor.Product != nil || ex.Extractor.Expiry != nil {
		t.Fatalf("%+v", ex)
	}
	if f := got[0].Pins[1]; f.Role != domain.RoleFactory || f.Schematic != nil {
		t.Fatalf("a factory without a recipe: %+v", f)
	}
}
