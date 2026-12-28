package httpwire_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/httpwire"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type item struct {
	Key      string        `json:"key"`
	Source   string        `json:"source"`
	Band     string        `json:"band"`
	Rank     uint8         `json:"rank"`
	Due      *clock.Millis `json:"due_unix_ms"`
	Title    string        `json:"title"`
	Detail   *string       `json:"detail"`
	Link     string        `json:"link"`
	Observed *clock.Millis `json:"observed_at_unix_ms"`
	Evidence string        `json:"evidence"`
}

type view struct {
	Items   []item `json:"items"`
	Snoozed []item `json:"snoozed"`
	Sources []struct {
		Module string `json:"module"`
		State  string `json:"state"`
	} `json:"sources"`
	Error string `json:"error"`
}

type console struct {
	Today       *view  `json:"today"`
	ActionError string `json:"action_error"`
}

type example struct {
	Name    string          `json:"name"`
	As      string          `json:"as"`
	Console console         `json:"console"`
	Request json.RawMessage `json:"request"`
	Resp    struct {
		Status       int             `json:"status"`
		Body         json.RawMessage `json:"body"`
		Headers      json.RawMessage `json:"headers"`
		ConsoleCalls json.RawMessage `json:"console_calls"`
	} `json:"response"`
}

type file struct {
	Capability string    `json:"capability"`
	Version    int       `json:"version"`
	Notes      string    `json:"notes"`
	Examples   []example `json:"examples"`
}

func toView(t *testing.T, v view) attention.View {
	t.Helper()
	conv := func(in []item) []attention.Item {
		out := []attention.Item{}
		for _, i := range in {
			b, ok := attention.ParseBand(i.Band)
			if !ok {
				t.Fatalf("band %q", i.Band)
			}
			out = append(out, attention.Item{Key: i.Key, Source: i.Source, Band: b, Rank: i.Rank, Due: i.Due,
				Title: i.Title, Detail: i.Detail, Link: i.Link, ObservedAt: i.Observed, Evidence: i.Evidence})
		}
		return out
	}
	out := attention.View{Items: conv(v.Items), Snoozed: conv(v.Snoozed)}
	for _, s := range v.Sources {
		st := attention.SourceOK
		if s.State == "unavailable" {
			st = attention.SourceUnavailable
		}
		out.Sources = append(out.Sources, attention.SourceReport{Module: s.Module, State: st})
	}
	return out
}

func sameJSON(t *testing.T, name string, got []byte, want json.RawMessage) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: encoder output is not JSON: %v\n%s", name, err, got)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", name, got, want)
	}
}

func errOf(code string) error {
	switch code {
	case "not_found":
		return attention.ErrNotFound
	case "too_many":
		return attention.ErrTooMany
	case "unavailable":
		return fmt.Errorf("storage: %w", attention.ErrTodayDown)
	}
	return nil
}

func TestEncoderMatchesTheFrozenTodayExamples(t *testing.T) {
	var f file
	cases.Load(t, "cases/http/today.json", &f)
	var views, errs int
	for _, e := range f.Examples {
		if e.As != "signed_in" {
			continue
		}
		switch {
		case e.Resp.Status == 200 && e.Console.Today != nil && len(e.Resp.Body) > 2:
			if e.Console.Today.Error != "" {
				continue
			}
			got, err := httpwire.EncodeView(toView(t, *e.Console.Today))
			if err != nil {
				t.Fatal(err)
			}
			sameJSON(t, e.Name, got, e.Resp.Body)
			views++
		case e.Resp.Status >= 400 && (e.Console.ActionError != "" || (e.Console.Today != nil && e.Console.Today.Error != "")):
			code := e.Console.ActionError
			if code == "" {
				code = e.Console.Today.Error
			}
			status, body := httpwire.EncodeError(errOf(code))
			if status != e.Resp.Status {
				t.Errorf("%s: status %d, want %d", e.Name, status, e.Resp.Status)
			}
			sameJSON(t, e.Name, body, e.Resp.Body)
			errs++
		}
	}
	if views < 2 || errs < 3 {
		t.Fatalf("too few examples used: views=%d errors=%d", views, errs)
	}
}

func TestEncoderNeverShowsRankOrEvidence(t *testing.T) {
	d := clock.Millis(1)
	got, err := httpwire.EncodeView(attention.View{Items: []attention.Item{{
		Key: "x:1", Source: "x", Band: attention.Blocked, Rank: 9, Due: &d, Title: "t", Link: "/app/x", Evidence: "secret-fingerprint",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	_ = json.Unmarshal(got, &v)
	it := v["items"].([]any)[0].(map[string]any)
	for _, k := range []string{"rank", "evidence"} {
		if _, ok := it[k]; ok {
			t.Errorf("%s reached the wire", k)
		}
	}
	if it["due_unix_ms"] != "1" {
		t.Errorf("due must be decimal text, got %#v", it["due_unix_ms"])
	}
	if v["snoozed"] == nil || v["sources"] == nil {
		t.Errorf("empty lists must be [] not null: %s", got)
	}
}

func TestUnknownErrorsAreUnavailableAndHideTheCause(t *testing.T) {
	status, body := httpwire.EncodeError(errors.New("pq: password authentication failed for user eve"))
	if status != 503 || string(body) != `{"error":"unavailable"}` {
		t.Fatalf("%d %s", status, body)
	}
}
