// Package httpwire encodes the Today console's answers into the frozen L02 JSON shapes
// (contracts/http/v1.openapi.yaml). Rank and evidence are internal and never leave the process.
package httpwire

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

type wireItem struct {
	Key        string        `json:"key"`
	Source     string        `json:"source"`
	Band       string        `json:"band"`
	Due        *clock.Millis `json:"due_unix_ms"`
	Title      string        `json:"title"`
	Detail     *string       `json:"detail"`
	Link       string        `json:"link"`
	ObservedAt *clock.Millis `json:"observed_at_unix_ms"`
}

type wireSource struct {
	Module string `json:"module"`
	State  string `json:"state"`
}

type wireView struct {
	Items   []wireItem   `json:"items"`
	Snoozed []wireItem   `json:"snoozed"`
	Sources []wireSource `json:"sources"`
}

func items(in []attention.Item) []wireItem {
	out := make([]wireItem, 0, len(in))
	for _, i := range in {
		out = append(out, wireItem{Key: i.Key, Source: i.Source, Band: i.Band.String(), Due: i.Due,
			Title: i.Title, Detail: i.Detail, Link: i.Link, ObservedAt: i.ObservedAt})
	}
	return out
}

// EncodeView renders the overview body. Lists are never null.
func EncodeView(v attention.View) ([]byte, error) {
	w := wireView{Items: items(v.Items), Snoozed: items(v.Snoozed), Sources: make([]wireSource, 0, len(v.Sources))}
	for _, s := range v.Sources {
		w.Sources = append(w.Sources, wireSource{Module: s.Module, State: s.State.String()})
	}
	return json.Marshal(w)
}

// EncodeError maps a console error to a status and a body. Anything the console did not
// classify answers 503 unavailable so no cause text reaches the browser.
func EncodeError(err error) (int, []byte) {
	code, status := "unavailable", http.StatusServiceUnavailable
	switch {
	case errors.Is(err, attention.ErrNotFound):
		code, status = "not_found", http.StatusNotFound
	case errors.Is(err, attention.ErrTooMany):
		code, status = "too_many", http.StatusConflict
	}
	body, _ := json.Marshal(map[string]string{"error": code})
	return status, body
}
