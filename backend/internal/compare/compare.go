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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Scenario is the shared input of both runs.
type Scenario struct {
	Name string `json:"name"`
	// Covers lists the routes the scenario exercises, as "METHOD /path/{param}" in the form of
	// contracts/http/routes.csv; a test fails when a route is covered by no scenario.
	Covers []string `json:"covers,omitempty"`
	Notes  string   `json:"notes,omitempty"`
	Seed   Seed     `json:"seed"`
	Steps  []Step   `json:"steps"`
}

// Seed describes the world before the first step.
type Seed struct {
	ClockUnixMs int64 `json:"clock_unix_ms"`
	// Config overrides the settings both backends are started with (EVE_COMPANION__ keys without
	// the prefix), for the disabled-module and flag scenarios.
	Config map[string]string `json:"config,omitempty"`
	// Fragments are extra synthetic SQL files (contracts/parity/fragments) loaded after the shared
	// snapshot, for state only some scenarios start from.
	Fragments []string `json:"fragments,omitempty"`
	// SDE selects the static data export the backends read: "" (the catalog of the snapshot),
	// "newer" or "malformed" (harness_sde_test.go).
	SDE        string          `json:"sde,omitempty"`
	Workspaces []SeedWorkspace `json:"workspaces"`
	ESI        []ESIRoute      `json:"esi"`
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
	// Headers are sent with the answer (ETag, Expires, X-Pages of a market feed).
	Headers map[string]string `json:"headers,omitempty"`
}

// Step is one request, optionally after the clock moved.
type Step struct {
	Name      string  `json:"name"`
	AdvanceMs int64   `json:"advance_ms"`
	Request   Request `json:"request"`
	// Replay sends the same request a second time right after the first and records both. A
	// correct backend answers a replay the same way, or refuses it the same way, and leaves the
	// same durable state; the second result is named "<name> (replay)".
	Replay bool `json:"replay,omitempty"`
	// ExpectStatus, when not zero, is the status both backends must answer. A scenario that
	// asks for the wrong thing would otherwise pass by failing identically in both.
	ExpectStatus int `json:"expect_status,omitempty"`
	// ExpectReplayStatus is the same for the replay; zero means the replay must answer
	// ExpectStatus.
	ExpectReplayStatus int `json:"expect_replay_status,omitempty"`
	// Save keeps a value of the response under a name, by JSON pointer (array indexes are
	// numbers). Later steps write it as {$name} in a path or body, so a step can use an
	// identifier the backend generated.
	Save map[string]string `json:"save,omitempty"`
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

// Starter is implemented by a target that must be started inside the environment (it needs the
// ESI stand-in's address, or the fixed clock) before the first step, and stopped after the last.
type Starter interface {
	Start(ctx context.Context, env *Env, sc Scenario) error
	Stop(ctx context.Context) error
}

// Observer is implemented by a target that can report its durable state. Run asks for it after
// every step, because even a read can write (a Today read refreshes planning and prunes
// snoozes).
type Observer interface {
	State(ctx context.Context, env *Env) (map[string]any, error)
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
	for k, v := range rt.Headers {
		w.Header().Set(k, v)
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
	// State is the durable state after the step, normalized; nil when the target reports none.
	State map[string]any
}

// Result is a whole run as compared.
type Result struct {
	Steps   []StepResult
	Facts   map[string]any
	Effects []Effect
}

// idRE matches the identifiers a backend generates: 32 lowercase hex digits (workspace, record
// ids) and hyphenated UUIDs (job and correlation ids).
var idRE = regexp.MustCompile(`\b(?:[0-9a-f]{32}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\b`)

// mapper rewrites identifiers into aliases: seeded ones by their alias, any other 32-hex id by
// order of first appearance.
type mapper struct {
	byID  map[string]string
	count int
	// vars are the values steps saved, per run.
	vars map[string]string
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
	if st, ok := t.(Starter); ok {
		if err := st.Start(ctx, env, sc); err != nil {
			return Result{}, fmt.Errorf("start: %w", err)
		}
		defer func() { _ = st.Stop(context.WithoutCancel(ctx)) }()
	}
	m := newMapper(env)
	m.vars = map[string]string{}
	var res Result
	for _, st := range sc.Steps {
		if _, ok := env.Workspaces[st.Request.As]; !ok {
			return Result{}, fmt.Errorf("step %q acts as unknown workspace %q", st.Name, st.Request.As)
		}
		if st.AdvanceMs > 0 {
			env.Clock.Advance(msDuration(st.AdvanceMs))
		}
		sends := []string{st.Name}
		if st.Replay {
			sends = append(sends, st.Name+" (replay)")
		}
		for i, name := range sends {
			sr, err := runOne(ctx, env, m, t, st, name, i == 0)
			if err != nil {
				return Result{}, err
			}
			res.Steps = append(res.Steps, sr)
		}
	}
	facts, err := t.Facts(ctx, env)
	if err != nil {
		return Result{}, fmt.Errorf("facts: %w", err)
	}
	res.Facts = m.value(facts).(map[string]any)
	// Requests of concurrent workers have no defined arrival order: they are compared as a sorted
	// list, so a different count or a different request still differs. Messages keep their order.
	esi := env.ESI.Requests()
	sort.SliceStable(esi, func(i, j int) bool { return esi[i].Detail < esi[j].Detail })
	res.Effects = append(esi, env.Discord.Messages()...)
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
		if !reflect.DeepEqual(x.State, y.State) {
			out = append(out, fmt.Sprintf("step %q: durable state differs\n%s", x.Name, stateDiff(x.State, y.State)))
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
		switch x := v.(type) {
		case map[string]any:
			v = x[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

var numRE = regexp.MustCompile(`"\{#([a-z0-9_]+)\}"`)

var varRE = regexp.MustCompile(`\{\$([a-z0-9_]+)\}`)

// substitute writes the saved values into a path or body.
func (m *mapper) substitute(s string) string {
	// "{#name}" in a body stands for the number itself, so a JSON number can be written.
	s = numRE.ReplaceAllStringFunc(s, func(x string) string {
		if v, ok := m.vars[numRE.FindStringSubmatch(x)[1]]; ok {
			return v
		}
		return x
	})
	return varRE.ReplaceAllStringFunc(s, func(x string) string {
		if v, ok := m.vars[varRE.FindStringSubmatch(x)[1]]; ok {
			return v
		}
		return x
	})
}

// runOne sends one request, normalizes its answer and, when the target can, its durable state.
func runOne(ctx context.Context, env *Env, m *mapper, t Target, st Step, name string, first bool) (StepResult, error) {
	rq := st.Request
	rq.Path = m.substitute(rq.Path)
	if len(rq.Body) > 0 {
		rq.Body = json.RawMessage(m.substitute(string(rq.Body)))
	}
	resp, err := t.Do(ctx, env, rq)
	if err != nil {
		return StepResult{}, fmt.Errorf("step %q: %w", name, err)
	}
	want := st.ExpectStatus
	if !first && st.ExpectReplayStatus != 0 {
		want = st.ExpectReplayStatus
	}
	if want != 0 && resp.Status != want {
		return StepResult{}, fmt.Errorf("step %q: status %d, the scenario expects %d: %s", name, resp.Status, want, resp.Body)
	}
	sr := StepResult{Name: name, Status: resp.Status}
	if len(resp.Body) > 0 {
		var v any
		if err := json.Unmarshal(resp.Body, &v); err != nil {
			return StepResult{}, fmt.Errorf("step %q: the body is not JSON: %w", name, err)
		}
		if first {
			for name, ptr := range st.Save {
				got := pointer(v, ptr)
				var text string
				switch x := got.(type) {
				case string:
					text = x
				case float64:
					text = strconv.FormatFloat(x, 'f', -1, 64)
				default:
					return StepResult{}, fmt.Errorf("step %q: %s is not a string or number in the response", st.Name, ptr)
				}
				m.vars[name] = text
			}
			for ptr, alias := range st.Binds {
				if _, ok := env.Workspaces[alias]; !ok {
					return StepResult{}, fmt.Errorf("step %q binds unknown workspace %q", name, alias)
				}
				got, ok := pointer(v, ptr).(string)
				if !ok {
					return StepResult{}, fmt.Errorf("step %q: %s is not a string in the response", name, ptr)
				}
				m.byID[got] = "<ws:" + alias + ">"
			}
		}
		sr.Body = m.value(v)
	}
	if ob, ok := t.(Observer); ok {
		state, err := ob.State(ctx, env)
		if err != nil {
			return StepResult{}, fmt.Errorf("step %q: state: %w", name, err)
		}
		sr.State = m.value(state).(map[string]any)
	}
	return sr, nil
}

// stateDiff names the tables and rows that differ, so a report points at the difference instead
// of dumping both states.
func stateDiff(a, b map[string]any) string {
	names := map[string]bool{}
	for k := range a {
		names[k] = true
	}
	for k := range b {
		names[k] = true
	}
	var sorted []string
	for k := range names {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	var out []string
	for _, k := range sorted {
		if reflect.DeepEqual(a[k], b[k]) {
			continue
		}
		ra, _ := a[k].([]any)
		rb, _ := b[k].([]any)
		out = append(out, fmt.Sprintf("  table %s: %d rows vs %d rows", k, len(ra), len(rb)))
		seen := map[string]int{}
		for _, r := range ra {
			seen[jsonOf(r)]++
		}
		for _, r := range rb {
			j := jsonOf(r)
			if seen[j] > 0 {
				seen[j]--
				continue
			}
			out = append(out, "    only in b: "+j)
		}
		for _, r := range ra {
			j := jsonOf(r)
			if _, ok := seen[j]; ok && seen[j] > 0 {
				seen[j]--
				out = append(out, "    only in a: "+j)
			}
		}
	}
	return strings.Join(out, "\n")
}
