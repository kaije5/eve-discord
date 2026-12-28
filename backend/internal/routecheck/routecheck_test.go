package routecheck_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/httpcontract"
	"github.com/kaije5/eve-discord/backend/internal/routecheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

func TestParseRustRoutes(t *testing.T) {
	src := map[string]string{
		"a.rs": `
const PATH: &str = "/auth/callback";
fn r() -> Router {
    Router::new()
        .route("/a", get(x).post(y))
        .route(
            "/b/{id}",
            put(p).delete(d),
        )
        .route("/c", axum::routing::delete(z))
        .route(PATH, get(cb))
        .route("/d", get(|| async { map.get("k") }))
        .route("/api/{*rest}", any(nf))
}
#[cfg(test)]
mod tests {
    fn t() { Router::new().route("/only-in-tests", get(x)); }
}
`,
		"m.rs": `
pub const PREFIX: &str = "/api/v1/monitoring";
fn router() -> Router {
    Router::new()
        .route(PREFIX, any(not_found))
        .route(&format!("{PREFIX}/{{*path}}"), any(dispatch))
}
fn dispatch() {
    let route = match path.as_str() {
        "overview" => Route::Overview,
        "history" => Route::History,
        _ => return nf(),
    };
}
`,
	}
	got, err := routecheck.ParseRust(src)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(got))
	for i, r := range got {
		names[i] = r.String()
	}
	wantSorted := []string{
		"GET /a",
		"POST /a",
		"ANY /api/v1/monitoring",
		"GET /api/v1/monitoring/history",
		"GET /api/v1/monitoring/overview",
		"ANY /api/{*rest}",
		"GET /auth/callback",
		"DELETE /b/{id}",
		"PUT /b/{id}",
		"DELETE /c",
		"GET /d",
	}
	if !reflect.DeepEqual(names, wantSorted) {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(names, "\n"), strings.Join(wantSorted, "\n"))
	}
}

func TestStripTestModulesKeepsProductionCodeAfterThem(t *testing.T) {
	src := "fn a() {}\n#[cfg(test)]\nmod tests {\n  fn t() { let s = \"}\"; if x { y } }\n}\nfn b() { .route(\"/after\", get(x)) }\n"
	got := routecheck.StripTestModules(src)
	if strings.Contains(got, "fn t()") || !strings.Contains(got, "fn a()") || !strings.Contains(got, "/after") {
		t.Fatalf("got %q", got)
	}
}

func TestProductionRoutesAfterATestModuleAreSeen(t *testing.T) {
	src := map[string]string{"x.rs": "#[cfg(test)]\nmod tests { fn t() { r.route(\"/t\", get(x)); } }\nfn p() { r.route(\"/p\", get(x)); }"}
	got, err := routecheck.ParseRust(src)
	if err != nil || len(got) != 1 || got[0].Path != "/p" {
		t.Fatalf("%v %v", got, err)
	}
}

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

func rustSources(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{"apps", "modules", "crates"} {
		_ = filepath.WalkDir(filepath.Join(repoRoot(t), dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".rs") {
				return err
			}
			// Test files register throwaway routes; production routers live elsewhere.
			if strings.Contains(p, "/tests/") || strings.HasSuffix(p, "_tests.rs") || strings.HasSuffix(p, "/tests.rs") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[p] = string(b)
			return nil
		})
	}
	if len(out) < 50 {
		t.Fatalf("found only %d Rust files", len(out))
	}
	return out
}

// The route inventory, the Rust router and the OpenAPI description must name the same routes.
func TestRustRoutesInventoryAndSpecAgree(t *testing.T) {
	rust, err := routecheck.ParseRust(rustSources(t))
	if err != nil {
		t.Fatal(err)
	}
	inv, err := routecheck.ReadInventory(filepath.Join(cases.Root(t), "http", "routes.csv"))
	if err != nil {
		t.Fatal(err)
	}
	// The callback path is the path of the configured redirect URI; the deployment registers
	// /auth/callback (docs/integrations/eve-sso.md).
	for i := range rust {
		if rust[i].Path == "{configured:path}" {
			rust[i].Path = "/auth/callback"
		}
	}
	for _, d := range routecheck.Compare("Rust router", rust, "contracts/http/routes.csv", routecheck.Routes(inv)) {
		t.Error(d)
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
