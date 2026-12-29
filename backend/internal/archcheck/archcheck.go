// Package archcheck enforces the package dependency graph of backend/ (ADR 0003 and 0040).
// It inspects go list output, including test imports, and checks sibling modules through helper
// packages as well as direct imports.
package archcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Pkg is the part of `go list -json` the checker reads.
type Pkg struct {
	ImportPath   string
	Imports      []string
	TestImports  []string
	XTestImports []string
	Standard     bool
	DepOnly      bool
	ForTest      string
}

// Violation is one broken rule. Detail names the import chain.
type Violation struct {
	Package string
	Rule    string
	Detail  string
}

func (v Violation) String() string { return fmt.Sprintf("%s: %s: %s", v.Package, v.Rule, v.Detail) }

// testDependencies are the only non-standard imports a kernel package's tests may use.
var testDependencies = map[string]bool{"pgregory.net/rapid": true}

type layer int

const (
	other layer = iota
	kernel
	domain
	application
	adapters
	platform
	testkit
	composition
	badLayout
)

type class struct {
	layer  layer
	module string // for module layers
	path   string // relative to the Go module
}

func classify(module, importPath string) (class, bool) {
	rel, ok := strings.CutPrefix(importPath, module+"/")
	if !ok {
		return class{}, false
	}
	c := class{path: rel}
	parts := strings.Split(rel, "/")
	switch {
	case parts[0] == "cmd":
		c.layer = composition
	case len(parts) >= 2 && parts[0] == "internal" && parts[1] == "app":
		c.layer = composition
	case len(parts) >= 2 && parts[0] == "internal" && parts[1] == "kernel":
		c.layer = kernel
	case len(parts) >= 2 && parts[0] == "internal" && parts[1] == "platform":
		c.layer = platform
	case len(parts) >= 2 && parts[0] == "internal" && parts[1] == "testkit":
		c.layer = testkit
	case len(parts) >= 3 && parts[0] == "internal" && parts[1] == "modules":
		c.module = parts[2]
		switch {
		case len(parts) >= 4 && parts[3] == "domain":
			c.layer = domain
		case len(parts) >= 4 && parts[3] == "application":
			c.layer = application
		case len(parts) >= 4 && parts[3] == "adapters":
			c.layer = adapters
		default:
			c.layer = badLayout
		}
	}
	return c, true
}

func isAuthority(c class) bool { return c.path == "internal/kernel/authority" }

// allowed reports whether a package of class a may import class b directly. Empty string means
// allowed; otherwise it is the rule name.
func allowed(a, b class, test bool) string {
	if a.layer == other {
		return ""
	}
	if b.layer == testkit && a.layer != testkit {
		if test {
			return ""
		}
		return "layer: testkit is for tests only"
	}
	if b.layer == composition && a.layer != composition {
		return "layer: only cmd may import the composition root"
	}
	if isAuthority(b) && a.layer != kernel && a.layer != adapters && a.layer != platform && a.layer != composition && a.layer != testkit {
		return "layer: only adapters, platform and the composition root may mint actors"
	}
	ok := false
	switch a.layer {
	case kernel, testkit:
		ok = b.layer == kernel
	case domain:
		ok = b.layer == kernel || (b.layer == domain && b.module == a.module)
	case application:
		ok = b.layer == kernel || (b.module == a.module && (b.layer == domain || b.layer == application))
	case adapters:
		ok = b.layer == kernel || b.layer == platform || b.layer == other ||
			(b.module == a.module && (b.layer == domain || b.layer == application || b.layer == adapters))
	case platform:
		ok = b.layer == kernel || b.layer == platform
	case composition:
		return ""
	case badLayout:
		return "layer: package under internal/modules/<name> must be domain, application or adapters"
	}
	if ok {
		return ""
	}
	if b.module != "" && a.module != "" && b.module != a.module {
		return "sibling module import"
	}
	return "layer: forbidden import direction"
}

// Check evaluates every package of the Go module against the rules.
func Check(module string, pkgs []Pkg) []Violation {
	byPath := map[string]Pkg{}
	for _, p := range pkgs {
		// Test variants share an import path prefix; the base entry has the real field values.
		if strings.Contains(p.ImportPath, " [") || strings.HasSuffix(p.ImportPath, ".test") || p.ForTest != "" {
			continue
		}
		byPath[p.ImportPath] = p
	}
	var out []Violation
	var roots []string
	for path := range byPath {
		if _, ours := classify(module, path); ours {
			roots = append(roots, path)
		}
	}
	sort.Strings(roots)
	for _, path := range roots {
		p := byPath[path]
		from, _ := classify(module, path)
		edges := []struct {
			to   string
			test bool
		}{}
		for _, i := range p.Imports {
			edges = append(edges, struct {
				to   string
				test bool
			}{i, false})
		}
		for _, i := range append(append([]string{}, p.TestImports...), p.XTestImports...) {
			edges = append(edges, struct {
				to   string
				test bool
			}{i, true})
		}
		for _, e := range edges {
			label := ""
			if e.test {
				label = "test import "
			}
			to, ours := classify(module, e.to)
			if !ours {
				if from.layer == kernel && !isStd(byPath, e.to) && !(e.test && testDependencies[e.to]) {
					out = append(out, Violation{path, "kernel packages use only the standard library", label + e.to})
				}
				continue
			}
			if rule := allowed(from, to, e.test); rule != "" {
				out = append(out, Violation{path, rule, label + path + " -> " + e.to})
			}
			if from.module != "" {
				if chain := reachSibling(module, byPath, e.to, from.module); chain != nil {
					// A direct sibling edge is already reported above; report only the helper path.
					if len(chain) > 1 || to.module == "" {
						out = append(out, Violation{path, "sibling module import", label + path + " -> " + strings.Join(chain, " -> ")})
					}
				}
			}
			if (from.layer == kernel || from.layer == platform) && to.layer != composition {
				if chain := reachLayer(module, byPath, e.to, func(c class) bool { return c.module != "" || c.layer == composition }); chain != nil && to.module == "" {
					out = append(out, Violation{path, "layer: reaches a feature module or the composition root", label + path + " -> " + strings.Join(chain, " -> ")})
				}
			}
		}
	}
	return dedupe(out)
}

func isStd(byPath map[string]Pkg, path string) bool {
	if p, ok := byPath[path]; ok {
		return p.Standard
	}
	return !strings.Contains(strings.SplitN(path, "/", 2)[0], ".")
}

// reachSibling walks production imports from start and returns the chain to the first package of
// another feature module, or nil.
func reachSibling(module string, byPath map[string]Pkg, start, own string) []string {
	return reachLayer(module, byPath, start, func(c class) bool { return c.module != "" && c.module != own })
}

func reachLayer(module string, byPath map[string]Pkg, start string, bad func(class) bool) []string {
	type node struct {
		path string
		prev int
	}
	queue := []node{{start, -1}}
	seen := map[string]bool{start: true}
	for i := 0; i < len(queue); i++ {
		n := queue[i]
		if c, ours := classify(module, n.path); ours {
			if bad(c) {
				var chain []string
				for j := i; j >= 0; j = queue[j].prev {
					chain = append([]string{queue[j].path}, chain...)
				}
				return chain
			}
			for _, next := range byPath[n.path].Imports {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, node{next, i})
				}
			}
		}
	}
	return nil
}

func dedupe(in []Violation) []Violation {
	seen := map[Violation]bool{}
	var out []Violation
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// CheckDir runs go list in dir (a Go module root) and checks the result.
func CheckDir(dir string) ([]Violation, error) {
	mod, err := goCmd(dir, "list", "-m")
	if err != nil {
		return nil, err
	}
	module := strings.TrimSpace(string(mod))
	raw, err := goCmd(dir, "list", "-json", "-deps", "-test", "./...")
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var pkgs []Pkg
	for dec.More() {
		var p Pkg
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	out := Check(module, pkgs)
	if root := filepath.Join(dir, "internal", "app"); dirExists(root) && module == backendModule {
		w, err := CheckWiring(module, root, BackendWiring)
		if err != nil {
			return nil, err
		}
		out = append(out, w...)
	}
	return out, nil
}

// backendModule is the Go module whose composition root BackendWiring describes.
const backendModule = "github.com/kaije5/eve-discord/backend"

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func goCmd(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}
