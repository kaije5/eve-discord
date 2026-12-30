package routecheck_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/httpcontract"
	"github.com/kaije5/eve-discord/backend/internal/routecheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

func TestCompareReportsBothDirections(t *testing.T) {
	a := []routecheck.Route{{Method: "GET", Path: "/x"}, {Method: "GET", Path: "/y"}}
	b := []routecheck.Route{{Method: "GET", Path: "/x"}, {Method: "POST", Path: "/z"}}
	d := routecheck.Compare("rust", a, "inventory", b)
	if len(d) != 2 || !strings.Contains(d[0], "GET /y") || !strings.Contains(d[1], "POST /z") {
		t.Fatalf("%v", d)
	}
	if d := routecheck.Compare("a", a, "b", a); len(d) != 0 {
		t.Fatalf("%v", d)
	}
}

func repoRoot(t *testing.T) string { return filepath.Dir(cases.Root(t)) }

// The route inventory and the OpenAPI description must name the same routes. The inventory was
// checked against the Rust router while the Rust build existed (G08 retirement); since then the
// parity scenarios must cover every inventoried route and the recorded results must hold on Go.
func TestRoutesInventoryAndSpecAgree(t *testing.T) {
	inv, err := routecheck.ReadInventory(filepath.Join(cases.Root(t), "http", "routes.csv"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := httpcontract.Load(filepath.Join(cases.Root(t), "http", "v1.openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var specRoutes []routecheck.Route
	for _, op := range spec.Operations() {
		specRoutes = append(specRoutes, routecheck.Route{Method: op.Method, Path: op.Path})
	}
	for _, d := range routecheck.Compare("OpenAPI", specRoutes, "routes.csv documented rows", routecheck.Documented(inv)) {
		t.Error(d)
	}
	// An inventory row marked frozen must be frozen in the spec too.
	frozen := map[string]bool{}
	for _, op := range spec.Operations() {
		frozen[op.Method+" "+op.Path] = op.Contract == "frozen"
	}
	for _, r := range inv {
		if r.Documented() && (r.Contract == "frozen") != frozen[r.Method+" "+r.Path] {
			t.Errorf("%s %s: routes.csv says %s, the spec disagrees", r.Method, r.Path, r.Contract)
		}
	}
}
