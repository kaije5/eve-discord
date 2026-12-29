// Package web is the browser adapter of colonies: GET /api/v1/colonies. The workspace comes from
// the authenticated session and from nothing in the request. A quantity that is not known is
// null with the basis "unknown", never zero.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// Console is what the route needs from the colonies use cases.
type Console interface {
	Overview(ctx context.Context, a actor.Actor) (application.Overview, error)
}

// Handler serves the colonies routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Console
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Console) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{{Pattern: "GET /api/v1/colonies", Handler: http.HandlerFunc(h.overview)}}
}

func write(w http.ResponseWriter, status int, body any) {
	hd := w.Header()
	hd.Set("Content-Type", "application/json")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, status int, code string) {
	write(w, status, map[string]string{"error": code})
}

// failure maps a use-case error to the documented answers. Anything unexpected is "unavailable"
// and never carries the cause.
func failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, colonies.ErrNotFound), errors.Is(err, colonies.ErrDisabled):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, colonies.ErrInvalid):
		fail(w, http.StatusBadRequest, "bad_request")
	case errors.Is(err, colonies.ErrWrongState), errors.Is(err, colonies.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	default:
		if !errors.Is(err, colonies.ErrUnavailable) {
			slog.Warn("colonies route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

type pinJSON struct {
	PinID  string  `json:"pin_id"`
	TypeID uint32  `json:"type_id"`
	Expiry *string `json:"expiry_unix_ms"`
}

type flagJSON struct {
	Kind   string  `json:"kind"`
	TypeID *uint32 `json:"type_id,omitempty"`
}

type expectedJSON struct {
	PinID  string  `json:"pin_id"`
	TypeID uint32  `json:"type_id"`
	Kind   string  `json:"kind"`
	Amount *string `json:"amount"`
	Basis  string  `json:"basis"`
	Until  *string `json:"until_unix_ms"`
}

type colonyJSON struct {
	CharacterID string         `json:"character_id"`
	PlanetID    string         `json:"planet_id"`
	PlanetType  string         `json:"planet_type"`
	LastUpdate  string         `json:"last_update_unix_ms"`
	ObservedAt  string         `json:"observed_at_unix_ms"`
	Pins        []pinJSON      `json:"pins"`
	Flags       []flagJSON     `json:"flags"`
	Expected    []expectedJSON `json:"expected"`
}

type pickupJSON struct {
	PickupID       string  `json:"pickup_id"`
	CharacterID    string  `json:"character_id"`
	PlanetID       string  `json:"planet_id"`
	TypeID         uint32  `json:"type_id"`
	ProposedAmount *string `json:"proposed_amount"`
	ProposedBasis  string  `json:"proposed_basis"`
	Collected      *string `json:"collected"`
	State          string  `json:"state"`
	ProposedAt     string  `json:"proposed_at_unix_ms"`
	ConfirmedAt    *string `json:"confirmed_at_unix_ms"`
}

type overviewJSON struct {
	Colonies []colonyJSON `json:"colonies"`
	Pickups  []pickupJSON `json:"pickups"`
}

func ms(t clock.Millis) string { return strconv.FormatInt(int64(t), 10) }

func optMs(t *clock.Millis) *string {
	if t == nil {
		return nil
	}
	s := ms(*t)
	return &s
}

func amount(n *uint64) *string {
	if n == nil {
		return nil
	}
	s := strconv.FormatUint(*n, 10)
	return &s
}

func flag(f colonies.Flag) flagJSON {
	out := flagJSON{Kind: f.Kind.String()}
	if f.Kind == colonies.MissingInputKind {
		t := uint32(f.Type)
		out.TypeID = &t
	}
	return out
}

// Encode is the wire form of an overview. Lists are never null.
func Encode(o application.Overview) any {
	out := overviewJSON{Colonies: []colonyJSON{}, Pickups: []pickupJSON{}}
	for _, c := range o.Colonies {
		cj := colonyJSON{CharacterID: strconv.FormatUint(c.Character.Get(), 10), PlanetID: strconv.FormatUint(c.PlanetID, 10),
			PlanetType: c.PlanetType, LastUpdate: ms(c.LastUpdate), ObservedAt: ms(c.ObservedAt),
			Pins: []pinJSON{}, Flags: []flagJSON{}, Expected: []expectedJSON{}}
		for _, p := range c.Pins {
			cj.Pins = append(cj.Pins, pinJSON{PinID: strconv.FormatUint(p.PinID, 10), TypeID: uint32(p.Type), Expiry: optMs(p.Expiry)})
		}
		for _, f := range c.Flags {
			cj.Flags = append(cj.Flags, flag(f))
		}
		for _, e := range c.Expected {
			cj.Expected = append(cj.Expected, expectedJSON{PinID: strconv.FormatUint(e.PinID, 10), TypeID: uint32(e.Type), Kind: e.Kind.String(),
				Amount: amount(e.Quantity.Amount), Basis: e.Quantity.Basis.String(), Until: optMs(e.Until)})
		}
		out.Colonies = append(out.Colonies, cj)
	}
	for _, p := range o.Pickups {
		out.Pickups = append(out.Pickups, pickupJSON{PickupID: p.ID, CharacterID: strconv.FormatUint(p.Character.Get(), 10),
			PlanetID: strconv.FormatUint(p.PlanetID, 10), TypeID: uint32(p.Type), ProposedAmount: amount(p.Proposed.Amount),
			ProposedBasis: p.Proposed.Basis.String(), Collected: amount(p.Collected), State: p.State.String(),
			ProposedAt: ms(p.ProposedAt), ConfirmedAt: optMs(p.ConfirmedAt)})
	}
	return out
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	o, err := h.svc.Overview(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, Encode(o))
}
