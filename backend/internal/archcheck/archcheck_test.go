package archcheck_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/archcheck"
)

const mod = "example.test/m"

func p(path string, imports ...string) archcheck.Pkg {
	return archcheck.Pkg{ImportPath: mod + "/" + path, Imports: qualify(imports)}
}

func qualify(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		if strings.HasPrefix(s, "internal/") || strings.HasPrefix(s, "cmd/") {
			s = mod + "/" + s
		}
		out[i] = s
	}
	return out
}

func std(path string) archcheck.Pkg { return archcheck.Pkg{ImportPath: path, Standard: true} }

func run(pkgs ...archcheck.Pkg) []archcheck.Violation {
	return archcheck.Check(mod, append(pkgs, std("fmt")))
}

func TestSiblingModuleImportIsForbidden(t *testing.T) {
	v := run(
		p("internal/modules/a/application", "internal/modules/b/domain"),
		p("internal/modules/b/domain"),
	)
	if len(v) != 1 || !strings.Contains(v[0].Rule, "sibling") {
		t.Fatalf("got %+v", v)
	}
}

func TestSiblingImportThroughAHelperIsForbidden(t *testing.T) {
	v := run(
		p("internal/modules/a/adapters", "internal/glue"),
		p("internal/glue", "internal/modules/b/application"),
		p("internal/modules/b/application"),
	)
	if len(v) == 0 {
		t.Fatal("transitive sibling import not detected")
	}
	if !strings.Contains(v[0].Detail, "internal/glue") {
		t.Fatalf("chain must name the helper: %+v", v[0])
	}
}

func TestTestVariantsAreChecked(t *testing.T) {
	a := p("internal/modules/a/application")
	a.TestImports = qualify([]string{"internal/modules/b/domain"})
	b := p("internal/modules/a/application")
	b.XTestImports = qualify([]string{"internal/modules/b/domain"})
	for _, x := range []archcheck.Pkg{a, b} {
		if v := run(x, p("internal/modules/b/domain")); len(v) == 0 {
			t.Fatalf("test import not detected: %+v", x)
		}
	}
}

func TestLayerRules(t *testing.T) {
	cases := []struct {
		name string
		from string
		to   string
		bad  bool
	}{
		{"domain to application", "internal/modules/a/domain", "internal/modules/a/application", true},
		{"application to own domain", "internal/modules/a/application", "internal/modules/a/domain", false},
		{"application to adapters", "internal/modules/a/application", "internal/modules/a/adapters", true},
		{"application to platform", "internal/modules/a/application", "internal/platform/pg", true},
		{"adapters to platform", "internal/modules/a/adapters", "internal/platform/pg", false},
		{"adapters to own application", "internal/modules/a/adapters", "internal/modules/a/application", false},
		{"platform to module", "internal/platform/pg", "internal/modules/a/domain", true},
		{"platform to app", "internal/platform/pg", "internal/app", true},
		{"kernel to platform", "internal/kernel/money", "internal/platform/pg", true},
		{"kernel to kernel", "internal/kernel/actor", "internal/kernel/authority", false},
		{"application to authority", "internal/modules/a/application", "internal/kernel/authority", true},
		{"domain to authority", "internal/modules/a/domain", "internal/kernel/authority", true},
		{"adapters to authority", "internal/modules/a/adapters", "internal/kernel/authority", false},
		{"application to actor", "internal/modules/a/application", "internal/kernel/actor", false},
		{"app to everything", "internal/app", "internal/modules/a/adapters", false},
		{"cmd to app", "cmd/companion", "internal/app", false},
		{"module to app", "internal/modules/a/adapters", "internal/app", true},
		{"unknown layer in module", "internal/modules/a/misc", "internal/kernel/money", true},
	}
	for _, c := range cases {
		v := run(p(c.from, c.to), p(c.to), p("internal/kernel/helper"), p("internal/kernel/authority"), p("internal/kernel/actor", "internal/kernel/authority"))
		var rel []archcheck.Violation
		for _, x := range v {
			if x.Package == mod+"/"+c.from {
				rel = append(rel, x)
			}
		}
		if (len(rel) > 0) != c.bad {
			t.Errorf("%s: violations=%+v want bad=%v", c.name, rel, c.bad)
		}
	}
}

func TestTestkitIsForTestsOnly(t *testing.T) {
	prod := p("internal/modules/a/domain", "internal/testkit/cases")
	if v := run(prod, p("internal/testkit/cases")); len(v) == 0 {
		t.Fatal("production import of testkit not detected")
	}
	test := p("internal/modules/a/domain")
	test.TestImports = qualify([]string{"internal/testkit/cases"})
	xtest := p("internal/modules/a/application")
	xtest.XTestImports = qualify([]string{"internal/testkit/actors"})
	if v := run(test, xtest, p("internal/testkit/cases"), p("internal/testkit/actors", "internal/kernel/authority"), p("internal/kernel/authority")); len(v) != 0 {
		t.Fatalf("testkit refused from tests: %+v", v)
	}
	// testkit itself may use only kernel packages.
	bad := p("internal/testkit/cases", "internal/modules/a/domain")
	if v := run(bad, p("internal/modules/a/domain")); len(v) == 0 {
		t.Fatal("testkit importing a module not detected")
	}
}

func TestKernelAllowsOnlyStandardLibrary(t *testing.T) {
	k := p("internal/kernel/money")
	k.Imports = []string{"fmt", "github.com/other/lib"}
	v := run(k, archcheck.Pkg{ImportPath: "github.com/other/lib"})
	if len(v) != 1 || !strings.Contains(v[0].Rule, "kernel") {
		t.Fatalf("got %+v", v)
	}
	kt := p("internal/kernel/money")
	kt.TestImports = []string{"pgregory.net/rapid"}
	if v := run(kt, archcheck.Pkg{ImportPath: "pgregory.net/rapid"}); len(v) != 0 {
		t.Fatalf("approved test dependency refused: %+v", v)
	}
}

func TestCleanGraphHasNoViolations(t *testing.T) {
	v := run(
		p("cmd/companion", "internal/app"),
		p("internal/app", "internal/modules/a/adapters", "internal/modules/b/adapters"),
		p("internal/modules/a/adapters", "internal/modules/a/application", "internal/platform/pg"),
		p("internal/modules/b/adapters", "internal/modules/b/application"),
		p("internal/modules/a/application", "internal/modules/a/domain", "internal/kernel/money"),
		p("internal/modules/b/application", "internal/modules/b/domain"),
		p("internal/modules/a/domain"), p("internal/modules/b/domain"),
		p("internal/platform/pg", "internal/kernel/money"),
		p("internal/kernel/money", "fmt"),
	)
	if len(v) != 0 {
		t.Fatalf("%+v", v)
	}
}

// The deliberately invalid fixture lives outside the application build (nested module under
// testdata) and must fail the real checker end to end.
func TestForbiddenFixtureFailsTheRealChecker(t *testing.T) {
	dir, _ := filepath.Abs("testdata/forbidden")
	v, err := archcheck.CheckDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, x := range v {
		got[x.Rule] = true
	}
	for _, want := range []string{"sibling module import", "layer"} {
		found := false
		for r := range got {
			if strings.Contains(r, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("fixture did not trigger %q; violations: %+v", want, v)
		}
	}
	// Direct, through-a-helper and test-variant paths are all present in the fixture.
	var direct, helper, testVariant bool
	for _, x := range v {
		direct = direct || strings.HasSuffix(x.Package, "/direct/application") && x.Rule == "sibling module import"
		helper = helper || strings.HasSuffix(x.Package, "/viahelper/adapters") && strings.Contains(x.Detail, "glue")
		testVariant = testVariant || strings.HasSuffix(x.Package, "/intest/application") && strings.Contains(x.Detail, "test import")
	}
	if !direct || !helper || !testVariant {
		t.Fatalf("direct=%v helper=%v testVariant=%v in %+v", direct, helper, testVariant, v)
	}
}

func TestRealBackendIsClean(t *testing.T) {
	dir, _ := filepath.Abs("../..")
	v, err := archcheck.CheckDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(v) != 0 {
		t.Fatalf("%+v", v)
	}
}
