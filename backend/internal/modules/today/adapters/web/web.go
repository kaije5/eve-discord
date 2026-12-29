// Package web is the browser adapter of Today: GET /api/v1/today and the snooze routes. The
// workspace comes from the authenticated session and from nothing in the request. A snooze key only
// names an item; the console answers not_found for a key that is not a current item of the
// workspace.
package web

import (
	"context"
	"net/http"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/httpwire"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// MaxKey is the longest key a snooze may name (the table's check).
const MaxKey = 200

// Console is what the routes need from the Today use cases.
type Console interface {
	Overview(ctx context.Context, a actor.Actor) (attention.View, error)
	Snooze(ctx context.Context, a actor.Actor, key string) error
	Unsnooze(ctx context.Context, a actor.Actor, key string) error
}

// Handler serves the Today routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Console
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Console) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/today", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "PUT /api/v1/today/snoozes/{key}", Handler: http.HandlerFunc(h.snooze)},
		{Pattern: "DELETE /api/v1/today/snoozes/{key}", Handler: http.HandlerFunc(h.unsnooze)},
	}
}

func write(w http.ResponseWriter, status int, body []byte) {
	hd := w.Header()
	hd.Set("Content-Type", "application/json")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func failure(w http.ResponseWriter, err error) {
	status, body := httpwire.EncodeError(err)
	write(w, status, body)
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Overview(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	body, err := httpwire.EncodeView(v)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, body)
}

func (h *Handler) act(w http.ResponseWriter, r *http.Request, do func(context.Context, actor.Actor, string) error) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	if key == "" || len(key) > MaxKey {
		failure(w, attention.ErrNotFound)
		return
	}
	if err := do(r.Context(), a, key); err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, []byte(`{}`))
}

func (h *Handler) snooze(w http.ResponseWriter, r *http.Request) { h.act(w, r, h.svc.Snooze) }

func (h *Handler) unsnooze(w http.ResponseWriter, r *http.Request) { h.act(w, r, h.svc.Unsnooze) }
