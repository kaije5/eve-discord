// Package web is the browser adapter of the grants module: the routes under /api/v1/grants. The
// workspace comes from the authenticated session and from nothing in the request; a grant of another
// workspace answers exactly like an unknown one.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// maxBody bounds what a start request may carry: one character id and a few feature names.
const maxBody = 4 << 10

// Service is what the routes need from the grants use cases.
type Service interface {
	List(ctx context.Context, a actor.Actor) ([]application.View, error)
	Offers() []domain.Feature
	StartConsent(ctx context.Context, a actor.Actor, ch id.Character, features []string) (string, error)
	DisconnectGrant(ctx context.Context, a actor.Actor, g id.Grant) error
}

// Handler serves the grants routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Service
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Service) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/grants", Handler: http.HandlerFunc(h.list)},
		{Pattern: "POST /api/v1/grants", Handler: http.HandlerFunc(h.start)},
		{Pattern: "DELETE /api/v1/grants/{grant_id}", Handler: http.HandlerFunc(h.disconnect)},
	}
}

func write(w http.ResponseWriter, status int, body any) {
	hd := w.Header()
	hd.Set("Content-Type", "application/json")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func fail(w http.ResponseWriter, status int, code string) {
	write(w, status, map[string]string{"error": code})
}

// failure maps a use-case error to the documented answers. Anything unexpected is "unavailable" and
// never carries the cause.
func failure(w http.ResponseWriter, err error) {
	var rej *domain.Rejection
	switch {
	case errors.As(err, &rej):
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": rej.Message})
	case errors.Is(err, domain.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found")
	default:
		if !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrBusy) {
			slog.Warn("grants route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

// sourceView is the sync state of one source of a grant; the times are decimal strings of Unix
// milliseconds, null until the source has run.
type sourceView struct {
	Source         string  `json:"source"`
	LastCompleteAt *string `json:"last_complete_at_unix_ms"`
	NextEligibleAt *string `json:"next_eligible_at_unix_ms"`
	State          string  `json:"state"`
}

func millisText(m *clock.Millis) *string {
	if m == nil {
		return nil
	}
	t := strconv.FormatInt(int64(*m), 10)
	return &t
}

type grantView struct {
	ID          string       `json:"id"`
	CharacterID string       `json:"character_id"`
	Scopes      []string     `json:"scopes"`
	Features    []string     `json:"features"`
	Status      string       `json:"status"`
	Sources     []sourceView `json:"sources"`
}

type offerView struct {
	ID     string   `json:"id"`
	Scopes []string `json:"scopes"`
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	gs, err := h.svc.List(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	offers := []offerView{}
	for _, f := range h.svc.Offers() {
		offers = append(offers, offerView{ID: f.Name, Scopes: f.Scopes})
	}
	grants := []grantView{}
	for _, g := range gs {
		sources := []sourceView{}
		for _, src := range g.Sources {
			sources = append(sources, sourceView{Source: src.Source, LastCompleteAt: millisText(src.LastCompleteAt),
				NextEligibleAt: millisText(src.NextEligibleAt), State: src.State})
		}
		grants = append(grants, grantView{ID: g.ID.String(), CharacterID: strconv.FormatUint(g.Character.Get(), 10),
			Scopes: nonNil(g.Scopes), Features: nonNil(g.Features), Status: string(g.Status), Sources: sources})
	}
	write(w, http.StatusOK, map[string]any{"offers": offers, "grants": grants})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body struct {
		CharacterID string   `json:"character_id"`
		Features    []string `json:"features"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	n, err := strconv.ParseUint(body.CharacterID, 10, 64)
	if err != nil || body.CharacterID == "" {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	url, err := h.svc.StartConsent(r.Context(), a, id.NewCharacter(n), body.Features)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, map[string]string{"authorize_url": url})
}

func (h *Handler) disconnect(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	gid, err := id.ParseGrant(r.PathValue("grant_id"))
	if err != nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.DisconnectGrant(r.Context(), a, gid); err != nil {
		failure(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
