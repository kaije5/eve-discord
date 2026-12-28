// Package compare runs one scenario against a target backend inside an isolated environment and
// reports differences between two runs. The environment is deterministic and synthetic: a manual
// clock, seeded workspaces with fixed identifiers, a recorded stand-in for ESI and a recording
// stand-in for Discord. Nothing leaves the process and no fixture holds real data.
//
// Two runs are compared on four things: HTTP status, the public response body, business facts the
// target reports, and external effects (the requests it sent to ESI and the messages it sent to
// Discord). Identifiers a target generates itself are mapped to stable aliases first, so two
// correct implementations that choose different identifiers do not differ.
package compare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Scenario is the shared input of both runs.
type Scenario struct {
	Name  string `json:"name"`
	Seed  Seed   `json:"seed"`
	Steps []Step `json:"steps"`
}

// Seed describes the world before the first step.
type Seed struct {
	ClockUnixMs int64           `json:"clock_unix_ms"`
	Workspaces  []SeedWorkspace `json:"workspaces"`
	ESI         []ESIRoute      `json:"esi"`
}

// SeedWorkspace is a workspace with a stable alias; the environment gives it a fixed id.
type SeedWorkspace struct {
	Alias      string   `json:"alias"`
	Characters []uint64 `json:"characters"`
}

// ESIRoute is one recorded synthetic ESI answer.
type ESIRoute struct {
	Path   string          `json:"path"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// Step is one request, optionally after the clock moved.
type Step struct {
	Name      string  `json:"name"`
	AdvanceMs int64   `json:"advance_ms"`
	Request   Request `json:"request"`
	// Binds names, by JSON pointer into the response, where a target reports the identifier it
	// generated for a seeded workspace. That identifier maps to the workspace's alias from then
	// on, in this and every later step.
	Binds map[string]string `json:"binds,omitempty"`
}

// Request is sent as the workspace named by As.
type Request struct {
	Method string          `json:"method"`
	Path   string          `json:"path"`
	As     string          `json:"as"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// Response is what a target answered.
type Response struct {
	Status int
	Body   json.RawMessage // nil when there is none
}

// Target is a backend under comparison.
type Target interface {
	// Do answers one request inside env.
	Do(ctx context.Context, env *Env, req Request) (Response, error)
	// Facts reports business state worth comparing, keyed by a stable name.
	Facts(ctx context.Context, env *Env) (map[string]any, error)
}

// Env is the isolated world a run happens in.
type Env struct {
	Clock      *clock.Manual
	Workspaces map[string]string // alias -> fixed 32-hex id
	Characters map[string][]uint64
	ESI        *ESIRecorder
	Discord    *DiscordSink
}

// NewEnv builds the world for a seed. Close it when done.
func NewEnv(seed Seed) (*Env, error) {
	env := &Env{
		Clock:      clock.NewManual(clock.Millis(seed.ClockUnixMs)),
		Workspaces: map[string]string{},
		Characters: map[string][]uint64{},
		Discord:    &DiscordSink{},
	}
	for i, w := range seed.Workspaces {
		if w.Alias == "" {
			return nil, fmt.Errorf("workspace %d has no alias", i)
		}
		if _, dup := env.Workspaces[w.Alias]; dup {
			return nil, fmt.Errorf("workspace alias %q repeated", w.Alias)
		}
		env.Workspaces[w.Alias] = fmt.Sprintf("%032x", i+1)
		env.Characters[w.Alias] = w.Characters
	}
	env.ESI = newESI(seed.ESI)
	return env, nil
}

// Close stops the ESI stand-in.
func (e *Env) Close() { e.ESI.srv.Close() }

// Effect is something a target did to the outside world.
type Effect struct {
	Kind   string // "esi" or "discord"
	Detail string
}

func (e Effect) String() string { return e.Kind + " " + e.Detail }

// ESIRecorder serves synthetic ESI answers and records every request it gets.
type ESIRecorder struct {
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]ESIRoute
	seen   []Effect
}

func newESI(routes []ESIRoute) *ESIRecorder {
	r := &ESIRecorder{routes: map[string]ESIRoute{}}
	for _, rt := range routes {
		r.routes[rt.Path] = rt
	}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	return r
}

// URL is the base URL a target must use for ESI.
func (r *ESIRecorder) URL() string { return r.srv.URL }

func (r *ESIRecorder) serve(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, k+"="+strings.Join(q[k], ","))
	}
	detail := req.Method + " " + req.URL.Path
	if len(parts) > 0 {
		detail += "?" + strings.Join(parts, "&")
	}
	// Headers ESI requires of every client (AGENTS.md): the presence and the date, not the
	// product string, are compared.
	detail += fmt.Sprintf(" user_agent=%t compat_date=%q", req.Header.Get("User-Agent") != "", req.Header.Get("X-Compatibility-Date"))
	r.mu.Lock()
	r.seen = append(r.seen, Effect{Kind: "esi", Detail: detail})
	rt, ok := r.routes[req.URL.Path]
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not recorded"}`))
		return
	}
	w.WriteHeader(rt.Status)
	_, _ = w.Write(rt.Body)
}

// Requests returns what was recorded so far, in arrival order.
func (r *ESIRecorder) Requests() []Effect {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Effect(nil), r.seen...)
}

// DiscordSink records direct messages. It never touches the network.
type DiscordSink struct {
	mu   sync.Mutex
	sent []Effect
}

// DirectMessage records a message to the workspace alias's owner.
func (d *DiscordSink) DirectMessage(alias, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent = append(d.sent, Effect{Kind: "discord", Detail: "dm " + alias + ": " + text})
}

// Messages returns what was sent so far.
func (d *DiscordSink) Messages() []Effect {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Effect(nil), d.sent...)
}

// StepResult is one step as compared.
type StepResult struct {
	Name   string
	Status int
	Body   any // normalized
}

// Result is a whole run as compared.
type Result struct {
	Steps   []StepResult
	Facts   map[string]any
	Effects []Effect
}

var idRE = regexp.MustCompile(`\b[0-9a-f]{32}\b`)

// mapper rewrites identifiers into aliases: seeded ones by their alias, any other 32-hex id by
// order of first appearance.
type mapper struct {
	byID  map[string]string
	count int
}

func newMapper(env *Env) *mapper {
	m := &mapper{byID: map[string]string{}}
	for alias, id := range env.Workspaces {
		m.byID[id] = "<ws:" + alias + ">"
	}
	return m
}

func (m *mapper) text(s string) string {
	return idRE.ReplaceAllStringFunc(s, func(id string) string {
		if a, ok := m.byID[id]; ok {
			return a
		}
		m.count++
		a := fmt.Sprintf("<id:%d>", m.count)
		m.byID[id] = a
		return a
	})
}

func (m *mapper) value(v any) any {
	switch x := v.(type) {
	case string:
		return m.text(x)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = m.value(x[i])
		}
		return out
	case map[string]any:
		// Aliases are numbered in order of appearance, so visit keys in a fixed order.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			out[k] = m.value(x[k])
		}
		return out
	}
	return v
}

// Run plays the scenario against a target in a fresh environment.
func Run(ctx context.Context, sc Scenario, t Target) (Result, error) {
	env, err := NewEnv(sc.Seed)
	if err != nil {
		return Result{}, err
	}
	defer env.Close()
	m := newMapper(env)
	var res Result
	for _, st := range sc.Steps {
		if _, ok := env.Workspaces[st.Request.As]; !ok {
			return Result{}, fmt.Errorf("step %q acts as unknown workspace %q", st.Name, st.Request.As)
		}
		if st.AdvanceMs > 0 {
			env.Clock.Advance(msDuration(st.AdvanceMs))
		}
		resp, err := t.Do(ctx, env, st.Request)
		if err != nil {
			return Result{}, fmt.Errorf("step %q: %w", st.Name, err)
		}
		sr := StepResult{Name: st.Name, Status: resp.Status}
		if len(resp.Body) > 0 {
			var v any
			if err := json.Unmarshal(resp.Body, &v); err != nil {
				return Result{}, fmt.Errorf("step %q: the body is not JSON: %w", st.Name, err)
			}
			for ptr, alias := range st.Binds {
				if _, ok := env.Workspaces[alias]; !ok {
					return Result{}, fmt.Errorf("step %q binds unknown workspace %q", st.Name, alias)
				}
				got, ok := pointer(v, ptr).(string)
				if !ok {
					return Result{}, fmt.Errorf("step %q: %s is not a string in the response", st.Name, ptr)
				}
				m.byID[got] = "<ws:" + alias + ">"
			}
			sr.Body = m.value(v)
		}
		res.Steps = append(res.Steps, sr)
	}
	facts, err := t.Facts(ctx, env)
	if err != nil {
		return Result{}, fmt.Errorf("facts: %w", err)
	}
	res.Facts = m.value(facts).(map[string]any)
	res.Effects = append(env.ESI.Requests(), env.Discord.Messages()...)
	for i := range res.Effects {
		res.Effects[i].Detail = m.text(res.Effects[i].Detail)
	}
	return res, nil
}

// Diff lists every difference between two runs, with a stable wording.
func Diff(a, b Result) []string {
	var out []string
	if len(a.Steps) != len(b.Steps) {
		return []string{fmt.Sprintf("step count %d vs %d", len(a.Steps), len(b.Steps))}
	}
	for i := range a.Steps {
		x, y := a.Steps[i], b.Steps[i]
		if x.Status != y.Status {
			out = append(out, fmt.Sprintf("step %q: status %d vs %d", x.Name, x.Status, y.Status))
		}
		if !reflect.DeepEqual(x.Body, y.Body) {
			out = append(out, fmt.Sprintf("step %q: body differs\n  a: %s\n  b: %s", x.Name, jsonOf(x.Body), jsonOf(y.Body)))
		}
	}
	if !reflect.DeepEqual(a.Facts, b.Facts) {
		out = append(out, fmt.Sprintf("facts differ\n  a: %s\n  b: %s", jsonOf(a.Facts), jsonOf(b.Facts)))
	}
	if !reflect.DeepEqual(a.Effects, b.Effects) {
		out = append(out, fmt.Sprintf("external effects differ\n  a: %v\n  b: %v", a.Effects, b.Effects))
	}
	return out
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ESIURL builds an absolute ESI URL for a path under the environment's stand-in.
func (e *Env) ESIURL(path string, q url.Values) string {
	u := e.ESI.URL() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func msDuration(ms int64) time.Duration { return time.Duration(ms) * time.Millisecond }

// pointer follows a JSON pointer (RFC 6901, without escapes) through decoded JSON.
func pointer(v any, ptr string) any {
	for _, part := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[part]
	}
	return v
}
