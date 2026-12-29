package httpcontract_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/httpcontract"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type example struct {
	Name    string `json:"name"`
	Request struct {
		Method string `json:"method"`
		Path   string `json:"path"`
		CSRF   string `json:"csrf"`
		Origin string `json:"origin"`
		// Body is a JSON value sent as its encoding; BodyText is sent as is (malformed bodies).
		// Both are read by the module's own runner, not here.
		Body     json.RawMessage `json:"body"`
		BodyText string          `json:"body_text"`
	} `json:"request"`
	Response struct {
		Status       int               `json:"status"`
		Body         json.RawMessage   `json:"body"`
		Headers      map[string]string `json:"headers"`
		SetCookie    []string          `json:"set_cookie"`
		ConsoleCalls []string          `json:"console_calls"`
	} `json:"response"`
	// Ignored by this package: the Rust runner and the Go encoder read them.
	As      string          `json:"as"`
	Cookie  string          `json:"cookie"`
	Note    string          `json:"note"`
	Console json.RawMessage `json:"console"`
}

type exampleFile struct {
	Capability string    `json:"capability"`
	Version    int       `json:"version"`
	Notes      string    `json:"notes"`
	Examples   []example `json:"examples"`
}

// samples stand in for the runner's placeholders so the schema checks see realistic values.
var samples = map[string]string{
	"<workspace_id>": "0123456789abcdef0123456789abcdef",
	"<unix_ms>":      "1765000000000",
	"<csrf_token>":   "csrf-sample",
}

func loadSpec(t *testing.T) *httpcontract.Spec {
	t.Helper()
	s, err := httpcontract.Load(filepath.Join(cases.Root(t), "http", "v1.openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func loadExamples(t *testing.T) map[string][]example {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(cases.Root(t), "cases", "http", "*.json"))
	if err != nil || len(files) < 3 {
		t.Fatalf("example files: %v %v", files, err)
	}
	out := map[string][]example{}
	for _, f := range files {
		var ef exampleFile
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		cases.Decode(t, raw, &ef)
		out[filepath.Base(f)] = ef.Examples
	}
	return out
}

func bodyOf(t *testing.T, e example) any {
	t.Helper()
	if len(e.Response.Body) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(e.Response.Body, &v); err != nil {
		t.Fatal(err)
	}
	return substitute(v)
}

func substitute(v any) any {
	switch x := v.(type) {
	case string:
		if s, ok := samples[x]; ok {
			return s
		}
		return x
	case []any:
		for i := range x {
			x[i] = substitute(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = substitute(x[k])
		}
	}
	return v
}

func TestEveryRouteIsInTheSpec(t *testing.T) {
	spec := loadSpec(t)
	ops := spec.Operations()
	if len(ops) < 55 {
		t.Fatalf("only %d operations", len(ops))
	}
	for _, op := range ops {
		if op.Contract != "frozen" && op.Contract != "inventoried" {
			t.Errorf("%s %s has contract %q", op.Method, op.Path, op.Contract)
		}
	}
}

func TestGoldenExamplesConformToTheSpec(t *testing.T) {
	spec := loadSpec(t)
	for file, examples := range loadExamples(t) {
		for _, e := range examples {
			t.Run(file+"/"+e.Name, func(t *testing.T) {
				if err := spec.ValidateResponse(e.Request.Method, e.Request.Path, e.Response.Status, bodyOf(t, e)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestEveryFrozenOperationHasAnExample(t *testing.T) {
	spec := loadSpec(t)
	seen := map[string]bool{}
	for _, examples := range loadExamples(t) {
		for _, e := range examples {
			if op, ok := spec.Match(e.Request.Method, e.Request.Path); ok {
				seen[op.Method+" "+op.Path] = true
			}
		}
	}
	var missing []string
	for _, op := range spec.Operations() {
		// The sign-in start and callback answer redirects, covered by the session examples.
		if op.Contract == "frozen" && !seen[op.Method+" "+op.Path] {
			missing = append(missing, op.Method+" "+op.Path)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("frozen operations without a golden example: %v", missing)
	}
}

func TestUnknownRouteOrStatusIsRefused(t *testing.T) {
	spec := loadSpec(t)
	if err := spec.ValidateResponse("GET", "/api/v1/nope", 200, nil); err == nil {
		t.Error("an unknown route was accepted as a success")
	}
	if err := spec.ValidateResponse("GET", "/nowhere", 404, nil); err == nil {
		t.Error("a path outside /api and the spec was accepted")
	}
	if err := spec.ValidateResponse("GET", "/api/v1/nope", 404, map[string]any{"error": "gone"}); err == nil {
		t.Error("a wrong error code for an unknown API path was accepted")
	}
	if err := spec.ValidateResponse("GET", "/api/v1/session/logout", 405, nil); err != nil {
		t.Errorf("405 for a wrong method: %v", err)
	}
	if err := spec.ValidateResponse("GET", "/api/v1/session/logout", 200, nil); err == nil {
		t.Error("200 for a wrong method was accepted")
	}
	if err := spec.ValidateResponse("GET", "/api/v1/today", 418, nil); err == nil {
		t.Error("an undeclared status was accepted")
	}
	if err := spec.ValidateResponse("POST", "/api/v1/today", 200, nil); err == nil {
		t.Error("an undeclared method was accepted")
	}
}

// The mutation tests prove the spec has teeth: every required field of every frozen body must
// matter, a unit change must be caught, and an extra field must be refused.
func TestMutationsAreCaught(t *testing.T) {
	spec := loadSpec(t)
	var dropped, retyped, extended int
	for file, examples := range loadExamples(t) {
		for _, e := range examples {
			if e.Response.Status != 200 || len(e.Response.Body) == 0 || string(e.Response.Body) == "{}" {
				continue
			}
			if op, ok := spec.Match(e.Request.Method, e.Request.Path); !ok || op.Contract != "frozen" {
				continue
			}
			base := bodyOf(t, e)
			for _, m := range mutations(t, e) {
				mutated := m.apply(bodyOf(t, e))
				err := spec.ValidateResponse(e.Request.Method, e.Request.Path, e.Response.Status, mutated)
				if err == nil {
					t.Errorf("%s/%s: %s went unnoticed", file, e.Name, m.name)
				}
				switch m.kind {
				case "drop":
					dropped++
				case "retype":
					retyped++
				case "extend":
					extended++
				}
			}
			_ = base
		}
	}
	if dropped < 20 || retyped < 4 || extended < 4 {
		t.Fatalf("too few mutations exercised: drop=%d retype=%d extend=%d", dropped, retyped, extended)
	}
}

type mutation struct {
	name, kind string
	apply      func(any) any
}

// mutations walks the example body and offers one change per top-level and first-level nested
// field.
func mutations(t *testing.T, e example) []mutation {
	t.Helper()
	var out []mutation
	var walk func(path []string, v any)
	at := func(root any, path []string) map[string]any {
		cur := root
		for _, p := range path {
			switch c := cur.(type) {
			case map[string]any:
				cur = c[p]
			case []any:
				var i int
				fmt.Sscanf(p, "%d", &i)
				cur = c[i]
			}
		}
		m, _ := cur.(map[string]any)
		return m
	}
	walk = func(path []string, v any) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			p := append([]string(nil), path...)
			out = append(out, mutation{"add a field under " + strings.Join(p, "."), "extend", func(root any) any {
				at(root, p)["surprise"] = true
				return root
			}})
			for _, k := range keys {
				k, child := k, x[k]
				cp := append(append([]string(nil), path...), k)
				out = append(out, mutation{"drop " + strings.Join(cp, "."), "drop", func(root any) any {
					delete(at(root, p), k)
					return root
				}})
				if s, ok := child.(string); ok && strings.HasSuffix(k, "_unix_ms") && s != "" {
					out = append(out, mutation{"send " + strings.Join(cp, ".") + " as a number", "retype", func(root any) any {
						at(root, p)[k] = 1765000000000.0
						return root
					}})
				}
				if _, ok := child.(bool); ok {
					out = append(out, mutation{"send " + strings.Join(cp, ".") + " as text", "retype", func(root any) any {
						at(root, p)[k] = "true"
						return root
					}})
				}
				walk(cp, child)
			}
		case []any:
			if len(x) > 0 {
				walk(append(append([]string(nil), path...), "0"), x[0])
			}
		}
	}
	walk(nil, bodyOf(t, e))
	return out
}
