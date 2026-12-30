package archcheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// WiringRules say which file of the composition root may reach which module's adapters. The
// composition root is where every module is built, so it may import any package, but a feature's
// wiring that builds another module's database or ESI adapter has made that feature depend on it
// (G05 exit). The sibling rule of Check keeps modules from importing each other; this one keeps the
// composition root from tying one module to another's adapter.
type WiringRules struct {
	// Files maps a non-test file of the root to the modules whose adapters it wires.
	Files map[string][]string
	// Shared lists identifiers any file may use from another module's adapters package, keyed by
	// the package path below internal/modules (for example a plan type the grants store declares).
	Shared map[string][]string
}

// BackendWiring is the table for backend/internal/app. A new module adds its wiring file here.
var BackendWiring = WiringRules{
	Files: map[string][]string{
		"alerts_discord.go": {"marketalerts", "marketdata"},
		"colonies.go":       {"colonies"},
		"contracts.go":      {"contracts"},
		"finance.go":        {"finance"},
		"identity.go":       {"accounts", "grants"},
		"industry.go":       {"industry"},
		"inventory.go":      {"inventory"},
		"logistics.go":      {"logistics"},
		"market.go":         {"marketalerts", "marketdata"},
		"monitoring.go":     {"marketalerts", "marketdata"},
		"planning.go":       {"planning"},
		"retention.go":      {"marketalerts", "marketdata"},
		"today.go":          {"today"},
	},
	Shared: map[string][]string{
		// The sync schedule a feature hands the grants store when it is consented to.
		"grants/adapters/pgstore": {"SyncPlan", "Sync"},
		// The interface a module's Discord command satisfies to join the accounts router.
		"accounts/adapters/discord": {"Extension", "Autocompleter"},
	},
}

// CheckWiring parses the non-test files of the composition root in dir and reports every import of
// a module's adapters package that WiringRules does not allow for that file.
func CheckWiring(module, dir string, rules WiringRules) ([]Violation, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	prefix := module + "/internal/modules/"
	var out []Violation
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		own := map[string]bool{}
		for _, m := range rules.Files[name] {
			own[m] = true
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, err
			}
			rest, ok := strings.CutPrefix(path, prefix)
			if !ok {
				continue
			}
			mod, tail, _ := strings.Cut(rest, "/")
			if !strings.HasPrefix(tail, "adapters") || own[mod] {
				continue
			}
			shared, hasShared := rules.Shared[rest]
			if !hasShared {
				out = append(out, Violation{"internal/app/" + name, "wiring: adapter of another module", name + " imports " + rest})
				continue
			}
			alias := filepath.Base(path)
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			allowed := map[string]bool{}
			for _, id := range shared {
				allowed[id] = true
			}
			used := map[string]bool{}
			ast.Inspect(f, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == alias && !allowed[sel.Sel.Name] {
						used[sel.Sel.Name] = true
					}
				}
				return true
			})
			names := make([]string, 0, len(used))
			for n := range used {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				out = append(out, Violation{"internal/app/" + name, "wiring: adapter of another module", fmt.Sprintf("%s uses %s.%s", name, rest, n)})
			}
		}
	}
	return out, nil
}
