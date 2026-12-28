// Package routecheck compares the routes the Rust reference registers with the route inventory
// and the OpenAPI description, so adding, removing or renaming a route fails a named test.
package routecheck

import (
	"encoding/csv"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Route is one method on one path.
type Route struct {
	Method string // GET, PUT, POST, DELETE or ANY
	Path   string
}

func (r Route) String() string { return r.Method + " " + r.Path }

var (
	routeCall   = regexp.MustCompile(`\.route\(`)
	strLit      = regexp.MustCompile(`^\s*"([^"]*)"`)
	ident       = regexp.MustCompile(`^\s*([A-Za-z_]+)\s*,`)
	constStr    = regexp.MustCompile(`const\s+([A-Z_]+)\s*:\s*&str\s*=\s*"([^"]*)"`)
	testModule  = regexp.MustCompile(`#\[cfg\(test\)\]\s*mod\s+\w+\s*\{`)
	formatCall  = regexp.MustCompile(`^\s*&format!\(\s*"\{([A-Z_]+)\}/\{\{\*path\}\}"\s*\)`)
	dispatchArm = regexp.MustCompile(`"([a-z_]+)"\s*=>\s*Route::\w+`)
)

// ParseRust extracts every registered route from Rust sources (path -> text). Test modules are
// ignored. A monitoring-style catch-all `{PREFIX}/{*path}` expands to the names listed in the
// file's dispatch table.
func ParseRust(sources map[string]string) ([]Route, error) {
	seen := map[string]Route{}
	add := func(r Route) { seen[r.String()] = r }
	for name, src := range sources {
		src = StripTestModules(src)
		consts := map[string]string{}
		for _, m := range constStr.FindAllStringSubmatch(src, -1) {
			consts[m[1]] = m[2]
		}
		for _, loc := range routeCall.FindAllStringIndex(src, -1) {
			rest := src[loc[1]:]
			end, err := closing(rest)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			call := rest[:end]
			var path string
			var dispatch string
			switch {
			case strLit.MatchString(call):
				path = strLit.FindStringSubmatch(call)[1]
			case ident.MatchString(call):
				id := ident.FindStringSubmatch(call)[1]
				v, ok := consts[id]
				switch {
				case ok:
					path = v
				case strings.ToUpper(id) == id:
					continue // a prefix constant used with a catch-all elsewhere
				default:
					// A path chosen at start-up (the OAuth callback follows the redirect URI).
					path = "{configured:" + id + "}"
				}
			case formatCall.MatchString(call):
				dispatch = consts[formatCall.FindStringSubmatch(call)[1]]
			default:
				return nil, fmt.Errorf("%s: cannot read the path of .route(%.40s", name, strings.TrimSpace(call))
			}
			if dispatch != "" {
				arms := dispatchArm.FindAllStringSubmatch(src, -1)
				if len(arms) == 0 {
					return nil, fmt.Errorf("%s: catch-all under %s without a dispatch table", name, dispatch)
				}
				for _, a := range arms {
					add(Route{Method: "GET", Path: dispatch + "/" + a[1]})
				}
				continue
			}
			after := call[strings.Index(call, ",")+1:]
			ms := topLevelMethods(after)
			if len(ms) == 0 {
				return nil, fmt.Errorf("%s: no method for %s", name, path)
			}
			for _, m := range ms {
				add(Route{Method: m, Path: path})
			}
		}
	}
	out := make([]Route, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	sortRoutes(out)
	return out, nil
}

// topLevelMethods finds get/put/post/delete/any calls that are not nested inside another call,
// so a handler body that happens to call `map.get(..)` is not read as a method.
func topLevelMethods(s string) []string {
	var out []string
	depth, start := 0, -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		switch w := s[start:end]; w {
		case "get", "put", "post", "delete", "any":
			out = append(out, strings.ToUpper(w))
		}
		start = -1
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			flush(i)
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case c == '(':
			if depth == 0 {
				flush(i)
			}
			depth++
			start = -1
		case c == ')':
			depth--
		case depth == 0 && (c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'):
			if start < 0 {
				start = i
			}
		default:
			if depth == 0 {
				start = -1
			}
		}
	}
	return out
}

// StripTestModules removes every `#[cfg(test)] mod name { ... }` body, matching braces and
// skipping string literals, so production code that follows a test module is still read.
func StripTestModules(src string) string {
	for {
		loc := testModule.FindStringIndex(src)
		if loc == nil {
			return src
		}
		depth, i := 1, loc[1]
		for ; i < len(src) && depth > 0; i++ {
			switch src[i] {
			case '"':
				for i++; i < len(src) && src[i] != '"'; i++ {
					if src[i] == '\\' {
						i++
					}
				}
			case '\'':
				// A char literal like '{' ; lifetimes ('a) have no closing quote nearby.
				if i+2 < len(src) && src[i+2] == '\'' {
					i += 2
				} else if i+3 < len(src) && src[i+1] == '\\' && src[i+3] == '\'' {
					i += 3
				}
			case '{':
				depth++
			case '}':
				depth--
			}
		}
		src = src[:loc[0]] + src[i:]
	}
}

// closing returns the index of the parenthesis that closes a call whose opening one was just
// consumed, skipping string literals.
func closing(s string) (int, error) {
	depth := 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, fmt.Errorf("unbalanced .route( call")
}

func sortRoutes(r []Route) {
	sort.Slice(r, func(i, j int) bool {
		if r[i].Path != r[j].Path {
			return r[i].Path < r[j].Path
		}
		return r[i].Method < r[j].Method
	})
}

// Compare lists routes only one side has, in a stable order: first the ones missing from b,
// then the ones missing from a.
func Compare(aName string, a []Route, bName string, b []Route) []string {
	has := func(rs []Route) map[string]bool {
		m := map[string]bool{}
		for _, r := range rs {
			m[r.String()] = true
		}
		return m
	}
	am, bm := has(a), has(b)
	var out []string
	for _, r := range sorted(a) {
		if !bm[r.String()] {
			out = append(out, fmt.Sprintf("%s has %s but %s does not", aName, r, bName))
		}
	}
	for _, r := range sorted(b) {
		if !am[r.String()] {
			out = append(out, fmt.Sprintf("%s has %s but %s does not", bName, r, aName))
		}
	}
	return out
}

func sorted(r []Route) []Route {
	c := append([]Route(nil), r...)
	sortRoutes(c)
	return c
}

// Row is one line of contracts/http/routes.csv.
type Row struct {
	Route
	Module   string
	Contract string // frozen, inventoried, static or fallback
}

// Documented reports whether the OpenAPI description must list the row.
func (r Row) Documented() bool { return r.Contract == "frozen" || r.Contract == "inventoried" }

// ReadInventory reads routes.csv.
func ReadInventory(path string) ([]Row, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(recs) < 2 || strings.Join(recs[0], ",") != "method,path,module,contract" {
		return nil, fmt.Errorf("%s: unexpected header", path)
	}
	var out []Row
	for _, rec := range recs[1:] {
		if len(rec) != 4 {
			return nil, fmt.Errorf("%s: bad row %v", path, rec)
		}
		switch rec[3] {
		case "frozen", "inventoried", "static", "fallback":
		default:
			return nil, fmt.Errorf("%s: unknown contract %q", path, rec[3])
		}
		out = append(out, Row{Route: Route{Method: rec[0], Path: rec[1]}, Module: rec[2], Contract: rec[3]})
	}
	return out, nil
}

// Routes drops the row details.
func Routes(rows []Row) []Route {
	out := make([]Route, len(rows))
	for i, r := range rows {
		out[i] = r.Route
	}
	return out
}

// Documented keeps the rows the OpenAPI description must list.
func Documented(rows []Row) []Route {
	var out []Route
	for _, r := range rows {
		if r.Documented() {
			out = append(out, r.Route)
		}
	}
	return out
}
