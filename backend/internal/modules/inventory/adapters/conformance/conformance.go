// Package conformance runs the shared stock scenarios (contracts/cases/inventory-reservations) against
// any inventory store: the in-memory one and the PostgreSQL one pass the same file. A backend only
// has to say how to create workspaces, observe stock and set floors; reservations go through the
// real use cases.
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
)

// Backend is a store under test with two workspaces already created.
type Backend interface {
	Store() application.Store
	// Observe commits a stock observation of one group at time at, as a snapshot sync would.
	Observe(ws id.Workspace, g inventory.GroupKey, eligible uint64, at clock.Millis) error
	// SetFloor protects a quantity of an item type; zero clears it.
	SetFloor(ws id.Workspace, t id.Type, quantity uint64) error
}

// Env connects the suite to a store and to the case files.
type Env struct {
	// New returns an empty backend that has the given workspaces. It is called once per run, so
	// every run starts from a clean state even on a shared database.
	New func(t *testing.T, workspaces ...id.Workspace) Backend
	// Load reads contracts/<rel> strictly into v.
	Load func(tb testing.TB, rel string, v any)
	// Runs of every scenario with a race step (each starts from fresh state).
	RaceRuns int
}

type groupJSON struct {
	Source     string `json:"source"`
	LocationID string `json:"location_id"`
	TypeID     uint32 `json:"type_id"`
}

type step struct {
	Op       string          `json:"op"`
	WS       string          `json:"ws"`
	Key      string          `json:"key"`
	Owner    string          `json:"owner"`
	Group    string          `json:"group"`
	Quantity uint64          `json:"quantity"`
	As       string          `json:"as"`
	Ref      string          `json:"ref"`
	Eligible uint64          `json:"eligible"`
	At       clock.Millis    `json:"at"`
	TypeID   uint32          `json:"type_id"`
	Set      clock.Millis    `json:"set"`
	Value    *bool           `json:"value"`
	Expect   json.RawMessage `json:"expect"`
	Steps    []step          `json:"steps"`
	Outcomes []outcome       `json:"expect_outcomes"`
}

type outcome struct {
	OK        json.RawMessage `json:"ok"`
	Err       string          `json:"err"`
	Available *uint64         `json:"available"`
}

type okBody struct {
	State  string `json:"state"`
	SameAs string `json:"same_as"`
}

type availExpect struct {
	Eligible, Reserved, Floor, Available, Deficit uint64
}

type file struct {
	Capability string               `json:"capability"`
	Version    int                  `json:"version"`
	Notes      string               `json:"notes"`
	Groups     map[string]groupJSON `json:"groups"`
	Scenarios  []struct {
		Name       string       `json:"name"`
		ClockStart clock.Millis `json:"clock_start_unix_ms"`
		Steps      []step       `json:"steps"`
	} `json:"scenarios"`
}

type rig struct {
	t      *testing.T
	be     Backend
	wsA    id.Workspace
	wsB    id.Workspace
	clock  *clock.Manual
	ids    *id.Sequence
	svc    *application.Service
	groups map[string]inventory.GroupKey
	refs   map[string]id.Reservation
	mu     sync.Mutex
}

func (r *rig) workspace(ws string) id.Workspace {
	switch ws {
	case "a":
		return r.wsA
	case "b":
		return r.wsB
	}
	r.t.Fatalf("unknown workspace %q", ws)
	return id.Workspace{}
}

func (r *rig) actor(ws string) actor.Actor { return authority.Mint(r.workspace(ws)) }

func (r *rig) group(name string) inventory.GroupKey { return r.groups[name] }

func (r *rig) rid(ref string) id.Reservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.refs[ref]; ok {
		return v
	}
	v, _ := id.ParseReservation(strings.Repeat("f", 32))
	return v
}

func errName(err error) (string, *uint64) {
	var ins *inventory.InsufficientError
	switch {
	case errors.As(err, &ins):
		return "insufficient", &ins.Available
	case errors.Is(err, inventory.ErrDisabled):
		return "disabled", nil
	case errors.Is(err, inventory.ErrInvalid):
		return "invalid", nil
	case errors.Is(err, inventory.ErrNotFound):
		return "not_found", nil
	case errors.Is(err, inventory.ErrWrongState):
		return "wrong_state", nil
	case errors.Is(err, inventory.ErrConflict):
		return "conflict", nil
	case errors.Is(err, inventory.ErrUnavailable):
		return "unavailable", nil
	}
	return "unclassified: " + err.Error(), nil
}

// do runs one operation and returns its observable outcome in the cases' vocabulary.
func (r *rig) do(s step) (res outcome, resv inventory.Reservation) {
	ctx := context.Background()
	var err error
	switch s.Op {
	case "reserve":
		resv, err = r.svc.Reserve(ctx, r.actor(s.WS), inventory.ReserveRequest{IdempotencyKey: s.Key, OwnerRef: s.Owner, Group: r.group(s.Group), Quantity: s.Quantity})
	case "release":
		err = r.svc.Release(ctx, r.actor(s.WS), r.rid(s.Ref))
	case "consume":
		err = r.svc.Consume(ctx, r.actor(s.WS), r.rid(s.Ref))
	default:
		r.t.Fatalf("op %q cannot run concurrently", s.Op)
	}
	if err != nil {
		name, avail := errName(err)
		return outcome{Err: name, Available: avail}, resv
	}
	if s.Op == "reserve" {
		body, _ := json.Marshal(okBody{State: resv.State.String()})
		return outcome{OK: body}, resv
	}
	return outcome{OK: json.RawMessage("true")}, resv
}

func (r *rig) check(s step, got outcome, resv inventory.Reservation) {
	r.t.Helper()
	var want outcome
	decode(r.t, s.Expect, &want)
	if got.Err != want.Err {
		r.t.Fatalf("%s %s: error %q want %q", s.Op, s.Key+s.Ref, got.Err, want.Err)
	}
	if (got.Available == nil) != (want.Available == nil) || (got.Available != nil && *got.Available != *want.Available) {
		r.t.Fatalf("%s: available %v want %v", s.Op, deref(got.Available), deref(want.Available))
	}
	if want.Err != "" {
		return
	}
	if string(want.OK) == "true" {
		return
	}
	var wantBody okBody
	decode(r.t, want.OK, &wantBody)
	if resv.State.String() != wantBody.State {
		r.t.Fatalf("reserve %s: state %s want %s", s.Key, resv.State, wantBody.State)
	}
	if wantBody.SameAs != "" && resv.ID != r.rid(wantBody.SameAs) {
		r.t.Fatalf("reserve %s: id %s is not the id of %s", s.Key, resv.ID, wantBody.SameAs)
	}
	if s.As != "" {
		r.mu.Lock()
		r.refs[s.As] = resv.ID
		r.mu.Unlock()
	}
}

func deref(p *uint64) any {
	if p == nil {
		return nil
	}
	return *p
}

func decode(tb testing.TB, raw []byte, v any) {
	tb.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		tb.Fatalf("decode: %v", err)
	}
}

func newWorkspace(t *testing.T) id.Workspace {
	t.Helper()
	w, err := id.ParseWorkspace(id.Random{}.Hex())
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func newRig(t *testing.T, env Env, f *file, start clock.Millis, enabled bool) *rig {
	wsA, wsB := newWorkspace(t), newWorkspace(t)
	r := &rig{t: t, be: env.New(t, wsA, wsB), wsA: wsA, wsB: wsB, clock: clock.NewManual(start),
		// A shared database sees every run: reservation ids must not repeat between runs.
		ids: id.NewSequence("inventory-scenarios-" + wsA.String()), groups: map[string]inventory.GroupKey{}, refs: map[string]id.Reservation{}}
	for name, g := range f.Groups {
		src, err := inventory.ParseSource(g.Source)
		if err != nil {
			t.Fatal(err)
		}
		loc, err := strconv.ParseUint(g.LocationID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		r.groups[name] = inventory.GroupKey{Source: src, LocationID: loc, TypeID: id.Type(g.TypeID)}
	}
	r.service(enabled)
	return r
}

func (r *rig) service(enabled bool) {
	r.svc = application.New(r.be.Store(), r.clock, r.ids, application.Options{ReservationsEnabled: enabled})
}

func (r *rig) run(s step) {
	r.t.Helper()
	switch s.Op {
	case "observe":
		if err := r.be.Observe(r.workspace(s.WS), r.group(s.Group), s.Eligible, s.At); err != nil {
			r.t.Fatal(err)
		}
	case "floor":
		if err := r.be.SetFloor(r.workspace(s.WS), id.Type(s.TypeID), s.Quantity); err != nil {
			r.t.Fatal(err)
		}
	case "clock":
		r.clock.Set(s.Set)
	case "reservations_enabled":
		r.service(*s.Value)
	case "reserve", "release", "consume":
		got, resv := r.do(s)
		r.check(s, got, resv)
	case "available":
		got, err := r.svc.Available(context.Background(), r.actor(s.WS), r.group(s.Group))
		if err != nil {
			r.t.Fatal(err)
		}
		var want struct {
			Eligible, Reserved, Floor, Available, Deficit uint64
		}
		decode(r.t, lower(r.t, s.Expect), &want)
		if got != (inventory.Availability{Eligible: want.Eligible, Reserved: want.Reserved, Floor: want.Floor, Available: want.Available, Deficit: want.Deficit}) {
			r.t.Fatalf("available: got %+v want %+v", got, want)
		}
	case "race":
		r.race(s)
	default:
		r.t.Fatalf("unknown op %q", s.Op)
	}
}

// lower makes the lower-case keys of an availability expectation match the Go field names.
func lower(t *testing.T, raw json.RawMessage) json.RawMessage {
	var m map[string]uint64
	decode(t, raw, &m)
	out := map[string]uint64{}
	for k, v := range m {
		out[strings.ToUpper(k[:1])+k[1:]] = v
	}
	b, _ := json.Marshal(out)
	return b
}

// race releases every step at once through a barrier and compares the outcomes as a multiset.
func (r *rig) race(s step) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]outcome, len(s.Steps))
	for i, st := range s.Steps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], _ = r.do(st)
		}()
	}
	close(start)
	wg.Wait()
	render := func(o outcome) string {
		b, _ := json.Marshal(struct {
			OK  string  `json:"ok,omitempty"`
			Err string  `json:"err,omitempty"`
			Av  *uint64 `json:"available,omitempty"`
		}{okState(o.OK), o.Err, o.Available})
		return string(b)
	}
	var got, want []string
	for _, o := range results {
		got = append(got, render(o))
	}
	for _, o := range s.Outcomes {
		want = append(want, render(o))
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		r.t.Fatalf("race outcomes\n got %v\nwant %v", got, want)
	}
}

func okState(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	if string(raw) == "true" {
		return "true"
	}
	var b okBody
	_ = json.Unmarshal(raw, &b)
	return b.State
}

// Run drives every scenario of the shared file against the backend.
func Run(t *testing.T, env Env) {
	t.Helper()
	var f file
	env.Load(t, "cases/inventory-reservations/scenarios.json", &f)
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range f.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			runs := 1
			for _, s := range sc.Steps {
				if s.Op == "race" {
					runs = max(env.RaceRuns, 1)
				}
			}
			for i := 0; i < runs; i++ {
				r := newRig(t, env, &f, sc.ClockStart, true)
				for _, s := range sc.Steps {
					r.run(s)
				}
			}
		})
	}
}
