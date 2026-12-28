package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/memory"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	wsA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type itemJSON struct {
	Key        string        `json:"key"`
	Source     string        `json:"source"`
	Band       string        `json:"band"`
	Rank       uint8         `json:"rank"`
	Due        *clock.Millis `json:"due_unix_ms"`
	Title      string        `json:"title"`
	Detail     *string       `json:"detail"`
	Link       string        `json:"link"`
	ObservedAt *clock.Millis `json:"observed_at_unix_ms"`
	Evidence   string        `json:"evidence"`
}

type generateJSON struct {
	Count     int    `json:"count"`
	KeyPrefix string `json:"key_prefix"`
	Band      string `json:"band"`
	Title     string `json:"title"`
	Link      string `json:"link"`
	Evidence  string `json:"evidence"`
}

type answerJSON struct {
	Items    []itemJSON    `json:"items"`
	Error    string        `json:"error"`
	Generate *generateJSON `json:"generate"`
}

type stepJSON struct {
	Op        string          `json:"op"`
	WS        string          `json:"ws"`
	Key       string          `json:"key"`
	KeyPrefix string          `json:"key_prefix"`
	From      int             `json:"from"`
	To        int             `json:"to"`
	Module    string          `json:"module"`
	Answer    *answerJSON     `json:"answer"`
	Expect    json.RawMessage `json:"expect"`
}

type expectView struct {
	Items      []string          `json:"items"`
	Snoozed    []string          `json:"snoozed"`
	Sources    []sourceReport    `json:"sources"`
	ObservedAt map[string]string `json:"observed_at"`
}

type sourceReport struct {
	Module string `json:"module"`
	State  string `json:"state"`
}

type scenarioFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Scenarios  []struct {
		Name       string       `json:"name"`
		ClockStart clock.Millis `json:"clock_start_unix_ms"`
		Sources    []struct {
			Module string     `json:"module"`
			Answer answerJSON `json:"answer"`
		} `json:"sources"`
		Steps []stepJSON `json:"steps"`
	} `json:"scenarios"`
}

func toItem(t testing.TB, j itemJSON) attention.Item {
	band, ok := attention.ParseBand(j.Band)
	if !ok {
		t.Fatalf("bad band %q", j.Band)
	}
	return attention.Item{Key: j.Key, Source: j.Source, Band: band, Rank: j.Rank, Due: j.Due, Title: j.Title, Detail: j.Detail, Link: j.Link, ObservedAt: j.ObservedAt, Evidence: j.Evidence}
}

// source answers for workspace a only; any other workspace has no items.
type source struct {
	t      testing.TB
	module string
	mu     sync.Mutex
	items  []attention.Item
	err    error
}

func (s *source) set(a answerJSON) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items, s.err = nil, nil
	switch a.Error {
	case "disabled":
		s.err = attention.ErrDisabled
	case "unavailable":
		s.err = attention.ErrUnavailable
	}
	for _, i := range a.Items {
		s.items = append(s.items, toItem(s.t, i))
	}
	if g := a.Generate; g != nil {
		for i := 0; i < g.Count; i++ {
			s.items = append(s.items, toItem(s.t, itemJSON{Key: fmt.Sprintf("%s%d", g.KeyPrefix, i), Source: strings.SplitN(g.KeyPrefix, ":", 2)[0], Band: g.Band, Rank: 1, Title: g.Title, Link: g.Link, Evidence: g.Evidence}))
		}
	}
}

func (s *source) Module() string { return s.module }

func (s *source) Items(_ context.Context, a actor.Actor) ([]attention.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if a.Workspace().String() != wsA {
		return nil, nil
	}
	return append([]attention.Item(nil), s.items...), nil
}

func errName(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, attention.ErrNotFound):
		return "not_found"
	case errors.Is(err, attention.ErrTooMany):
		return "too_many"
	case errors.Is(err, attention.ErrTodayDown):
		return "unavailable"
	}
	return "unclassified: " + err.Error()
}

func keys(items []attention.Item) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i.Key)
	}
	return out
}

func TestSharedTodayScenarios(t *testing.T) {
	var f scenarioFile
	cases.Load(t, "cases/attention-today/scenarios.json", &f)
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range f.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			var srcs []*source
			for _, s := range sc.Sources {
				x := &source{t: t, module: s.Module}
				x.set(s.Answer)
				srcs = append(srcs, x)
			}
			store := memory.NewSnoozes()
			clk := clock.NewManual(sc.ClockStart)
			build := func() *application.Service {
				var list []application.Source
				for _, s := range srcs {
					list = append(list, s)
				}
				return application.New(list, store, clk)
			}
			svc := build()
			ctx := context.Background()
			who := func(name string) actor.Actor { return actors.For(t, map[string]string{"a": wsA, "b": wsB}[name]) }
			for _, st := range sc.Steps {
				switch st.Op {
				case "overview":
					view, err := svc.Overview(ctx, who(st.WS))
					if err != nil {
						t.Fatal(err)
					}
					var want expectView
					cases.Decode(t, st.Expect, &want)
					if got := keys(view.Items); !reflect.DeepEqual(got, want.Items) {
						t.Fatalf("items %v want %v", got, want.Items)
					}
					if got := keys(view.Snoozed); !reflect.DeepEqual(got, want.Snoozed) {
						t.Fatalf("snoozed %v want %v", got, want.Snoozed)
					}
					if want.Sources != nil {
						var got []sourceReport
						for _, r := range view.Sources {
							got = append(got, sourceReport{r.Module, r.State.String()})
						}
						if !reflect.DeepEqual(got, want.Sources) {
							t.Fatalf("sources %v want %v", got, want.Sources)
						}
					}
					for key, at := range want.ObservedAt {
						for _, i := range append(append([]attention.Item{}, view.Items...), view.Snoozed...) {
							if i.Key == key && (i.ObservedAt == nil || fmt.Sprint(*i.ObservedAt) != at) {
								t.Fatalf("observed_at of %s = %v want %s", key, i.ObservedAt, at)
							}
						}
					}
				case "snooze", "unsnooze":
					var err error
					if st.Op == "snooze" {
						err = svc.Snooze(ctx, who(st.WS), st.Key)
					} else {
						err = svc.Unsnooze(ctx, who(st.WS), st.Key)
					}
					expectOutcome(t, st, errName(err))
				case "snooze_range":
					for i := st.From; i < st.To; i++ {
						expectOutcome(t, st, errName(svc.Snooze(ctx, who(st.WS), fmt.Sprintf("%s%d", st.KeyPrefix, i))))
					}
				case "set_source":
					for _, s := range srcs {
						if s.module == st.Module {
							s.set(*st.Answer)
						}
					}
				case "restart":
					svc = build()
				default:
					t.Fatalf("unknown op %q", st.Op)
				}
			}
		})
	}
}

func expectOutcome(t *testing.T, st stepJSON, got string) {
	t.Helper()
	var want struct {
		OK  bool   `json:"ok"`
		Err string `json:"err"`
	}
	cases.Decode(t, st.Expect, &want)
	if got != want.Err {
		t.Fatalf("%s %s: %q want %q", st.Op, st.Key, got, want.Err)
	}
}

// A seventh provider using an existing band needs no change to the service, ranking or store.
func TestSeventhProviderNeedsNoAggregatorChange(t *testing.T) {
	mk := func(module string) *source {
		s := &source{t: t, module: module}
		s.set(answerJSON{Items: []itemJSON{{Key: module + ":x", Source: module, Band: "blocked", Rank: 1, Title: "t", Link: "/app/x", Evidence: "e"}}})
		return s
	}
	var list []application.Source
	for _, m := range []string{"colonies", "contracts", "logistics", "industry", "planning", "grants", "seventh"} {
		list = append(list, mk(m))
	}
	svc := application.New(list, memory.NewSnoozes(), clock.NewManual(1))
	view, err := svc.Overview(context.Background(), actors.For(t, wsA))
	if err != nil || len(view.Items) != 7 || len(view.Sources) != 7 {
		t.Fatalf("%d items, %d sources, %v", len(view.Items), len(view.Sources), err)
	}
	if err := svc.Snooze(context.Background(), actors.For(t, wsA), "seventh:x"); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledCallerStopsTheRead(t *testing.T) {
	s := &source{t: t, module: "m"}
	s.set(answerJSON{})
	svc := application.New([]application.Source{s}, memory.NewSnoozes(), clock.NewManual(1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.Overview(ctx, actors.For(t, wsA)); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

// Sources that fail with an unknown error are reported unavailable and never leak the text.
func TestUnclassifiedSourceErrorIsUnavailableNotFatal(t *testing.T) {
	bad := &failing{}
	ok := &source{t: t, module: "ok"}
	ok.set(answerJSON{Items: []itemJSON{{Key: "ok:1", Source: "ok", Band: "needs_now", Rank: 1, Title: "t", Link: "/app/x", Evidence: "e"}}})
	svc := application.New([]application.Source{bad, ok}, memory.NewSnoozes(), clock.NewManual(1))
	view, err := svc.Overview(context.Background(), actors.For(t, wsA))
	if err != nil || len(view.Items) != 1 || view.Sources[0].State != attention.SourceUnavailable {
		t.Fatalf("%+v %v", view, err)
	}
}

type failing struct{}

func (failing) Module() string { return "bad" }
func (failing) Items(context.Context, actor.Actor) ([]attention.Item, error) {
	return nil, errors.New("pq: connection refused at 10.0.0.9")
}
