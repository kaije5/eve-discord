// Package httpcontract reads the frozen OpenAPI description of the L02 web API and checks
// responses against it. The golden examples in contracts/cases/http are validated here, so a
// changed field, unit or status fails a named test.
package httpcontract

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

// Operation is one method on one path template.
type Operation struct {
	Method    string
	Path      string
	Module    string
	Contract  string // "frozen" or "inventoried"
	responses map[string]any
}

// Spec is the loaded description.
type Spec struct {
	doc  map[string]any
	ops  []Operation
	comp *jsonschema.Compiler
}

const resource = "mem://v1.openapi.json"

var methods = []string{"get", "put", "post", "delete"}

// Load reads and indexes an OpenAPI file.
func Load(path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("openapi: %w", err)
	}
	// yaml.v3 yields map[string]any for string keys; round-trip through JSON so the schema
	// compiler sees plain JSON values.
	js, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("openapi: %w", err)
	}
	var plain map[string]any
	if err := json.Unmarshal(js, &plain); err != nil {
		return nil, err
	}
	s := &Spec{doc: plain, comp: jsonschema.NewCompiler()}
	if err := s.comp.AddResource(resource, plain); err != nil {
		return nil, fmt.Errorf("openapi: %w", err)
	}
	paths, _ := plain["paths"].(map[string]any)
	if len(paths) == 0 {
		return nil, fmt.Errorf("openapi: no paths")
	}
	for p, item := range paths {
		im, _ := item.(map[string]any)
		for _, m := range methods {
			o, ok := im[m].(map[string]any)
			if !ok {
				continue
			}
			op := Operation{Method: strings.ToUpper(m), Path: p}
			op.Contract, _ = o["x-contract"].(string)
			if tags, ok := o["tags"].([]any); ok && len(tags) == 1 {
				op.Module, _ = tags[0].(string)
			}
			op.responses, _ = o["responses"].(map[string]any)
			if len(op.responses) == 0 {
				return nil, fmt.Errorf("openapi: %s %s has no responses", op.Method, p)
			}
			s.ops = append(s.ops, op)
		}
	}
	sort.Slice(s.ops, func(i, j int) bool {
		if s.ops[i].Path != s.ops[j].Path {
			return s.ops[i].Path < s.ops[j].Path
		}
		return s.ops[i].Method < s.ops[j].Method
	})
	return s, nil
}

// Operations lists every method and path, ordered by path then method.
func (s *Spec) Operations() []Operation { return append([]Operation(nil), s.ops...) }

// Match finds the operation for a request. The query string is ignored; path segments are not
// decoded, so an encoded separator stays inside its segment.
func (s *Spec) Match(method, rawPath string) (Operation, bool) {
	if i := strings.IndexByte(rawPath, '?'); i >= 0 {
		rawPath = rawPath[:i]
	}
	segs := strings.Split(strings.Trim(rawPath, "/"), "/")
	for _, op := range s.ops {
		if op.Method != strings.ToUpper(method) {
			continue
		}
		tmpl := strings.Split(strings.Trim(op.Path, "/"), "/")
		if len(tmpl) != len(segs) {
			continue
		}
		ok := true
		for i, t := range tmpl {
			if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
				if segs[i] == "" {
					ok = false
				}
				continue
			}
			if t != segs[i] {
				ok = false
			}
		}
		if ok {
			return op, true
		}
	}
	return Operation{}, false
}

// ValidateResponse checks status and body for the operation a request names. A nil body means
// the response carries none.
func (s *Spec) ValidateResponse(method, rawPath string, status int, body any) error {
	op, ok := s.Match(method, rawPath)
	if !ok {
		return s.fallback(method, rawPath, status, body)
	}
	resp, ok := op.responses[strconv.Itoa(status)]
	if !ok {
		resp, ok = op.responses["default"]
	}
	if !ok {
		return fmt.Errorf("%s %s does not declare status %d", op.Method, op.Path, status)
	}
	ptr, err := s.schemaPointer(op, resp)
	if err != nil {
		return err
	}
	if ptr == "" {
		if body != nil {
			return fmt.Errorf("%s %s status %d declares no body", op.Method, op.Path, status)
		}
		return nil
	}
	if body == nil {
		return fmt.Errorf("%s %s status %d needs a JSON body", op.Method, op.Path, status)
	}
	sch, err := s.comp.Compile(resource + "#" + ptr)
	if err != nil {
		return fmt.Errorf("compile %s: %w", ptr, err)
	}
	if err := sch.Validate(body); err != nil {
		return fmt.Errorf("%s %s status %d: %w", op.Method, op.Path, status, err)
	}
	return nil
}

// fallback covers what the router answers for requests that match no operation: 405 when the
// path exists under another method, and the JSON not_found error for any other /api path.
func (s *Spec) fallback(method, rawPath string, status int, body any) error {
	path := rawPath
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	for _, m := range methods {
		if _, ok := s.Match(m, path); ok && strings.ToUpper(m) != strings.ToUpper(method) {
			if status != 405 {
				return fmt.Errorf("%s %s: the path exists under another method; want 405, got %d", method, rawPath, status)
			}
			return nil
		}
	}
	if !strings.HasPrefix(path, "/api/") {
		return fmt.Errorf("no operation for %s %s", method, rawPath)
	}
	if status != 404 {
		return fmt.Errorf("%s %s: an unknown API path answers 404, got %d", method, rawPath, status)
	}
	sch, err := s.comp.Compile(resource + "#/components/schemas/ErrorNotFound")
	if err != nil {
		return err
	}
	if body == nil {
		return fmt.Errorf("%s %s: the 404 needs a JSON error body", method, rawPath)
	}
	return sch.Validate(body)
}

// schemaPointer returns the JSON pointer of the response body schema, or "" when none.
func (s *Spec) schemaPointer(op Operation, resp any) (string, error) {
	rm, _ := resp.(map[string]any)
	base := ""
	if ref, ok := rm["$ref"].(string); ok {
		if !strings.HasPrefix(ref, "#/components/responses/") {
			return "", fmt.Errorf("unsupported response ref %q", ref)
		}
		base = strings.TrimPrefix(ref, "#")
		cur := s.doc
		var node any = cur
		for _, part := range strings.Split(strings.TrimPrefix(base, "/"), "/") {
			m, _ := node.(map[string]any)
			node = m[unescape(part)]
		}
		rm, _ = node.(map[string]any)
		if rm == nil {
			return "", fmt.Errorf("dangling ref %q in %s %s", ref, op.Method, op.Path)
		}
	} else {
		return "", nil // inline responses in this spec never carry a body
	}
	content, _ := rm["content"].(map[string]any)
	if _, ok := content["application/json"]; !ok {
		return "", nil
	}
	return base + "/content/application~1json/schema", nil
}

func unescape(p string) string {
	p = strings.ReplaceAll(p, "~1", "/")
	p = strings.ReplaceAll(p, "~0", "~")
	if u, err := url.PathUnescape(p); err == nil {
		return u
	}
	return p
}
