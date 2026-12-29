// Package web is the browser adapter of industry: GET /api/v1/industry and
// POST /api/v1/industry/plans/{id}/deliver. The workspace comes from the authenticated session and
// from nothing in the request. Counts and runs go out as decimal strings, as the Rust API sent them.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// maxBody bounds the deliver request: one number.
const maxBody = 4 << 10

// Console is what the routes need from the industry use cases.
type Console interface {
	Overview(ctx context.Context, ws id.Workspace) (industry.Overview, error)
	Deliver(ctx context.Context, ws id.Workspace, planID string, quantity uint64) (industry.PlanView, error)
}

// Handler serves the industry routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Console
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Console) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/industry", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "POST /api/v1/industry/plans/{id}/deliver", Handler: http.HandlerFunc(h.deliver)},
	}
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
// and never carries the cause; only an InvalidError's own message is shown.
func failure(w http.ResponseWriter, err error) {
	var invalid *industry.InvalidError
	switch {
	case errors.As(err, &invalid):
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": invalid.Message})
	case errors.Is(err, industry.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, industry.ErrFrozen):
		fail(w, http.StatusConflict, "frozen")
	case errors.Is(err, industry.ErrShortfall):
		fail(w, http.StatusConflict, "shortfall")
	case errors.Is(err, industry.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	default:
		if !errors.Is(err, industry.ErrUnavailable) {
			slog.Warn("industry route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

type blueprintJSON struct {
	ID            string  `json:"id"`
	BlueprintType uint32  `json:"blueprint_type_id"`
	ProductType   uint32  `json:"product_type_id"`
	Kind          string  `json:"kind"`
	RunsRemaining *string `json:"runs_remaining"`
	CommittedRuns string  `json:"committed_runs"`
	ME            uint8   `json:"me_level"`
	TE            uint8   `json:"te_level"`
	Owner         *string `json:"owner_character_id"`
	RecipeVersion string  `json:"recipe_version"`
}

type inputJSON struct {
	TypeID          uint32 `json:"type_id"`
	Quantity        string `json:"quantity"`
	ReservationHeld bool   `json:"reservation_held"`
}

type planJSON struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	BlueprintID     string      `json:"blueprint_id"`
	ProductType     uint32      `json:"product_type_id"`
	Runs            string      `json:"runs"`
	Status          string      `json:"status"`
	EndsAt          *string     `json:"ends_at_unix_ms"`
	InstallFee      *string     `json:"install_fee"`
	ExpectedOutput  string      `json:"expected_output"`
	DeliveredOutput *string     `json:"delivered_output"`
	Inputs          []inputJSON `json:"inputs"`
	Version         uint64      `json:"version"`
}

type overviewJSON struct {
	PlansEnabled bool            `json:"plans_enabled"`
	Blueprints   []blueprintJSON `json:"blueprints"`
	Plans        []planJSON      `json:"plans"`
}

func u64(n uint64) string { return strconv.FormatUint(n, 10) }

func optU64(n *uint64) *string {
	if n == nil {
		return nil
	}
	s := u64(*n)
	return &s
}

func plan(p industry.PlanView) planJSON {
	out := planJSON{
		ID: p.ID, Name: p.Name, BlueprintID: p.BlueprintID, ProductType: uint32(p.ProductType),
		Runs: u64(p.Runs), Status: p.Status.String(), ExpectedOutput: u64(p.ExpectedOutput),
		DeliveredOutput: optU64(p.DeliveredOutput), Version: p.Version, Inputs: []inputJSON{},
	}
	if p.EndsAt != nil {
		s := strconv.FormatInt(int64(*p.EndsAt), 10)
		out.EndsAt = &s
	}
	if p.InstallFee != nil {
		s := p.InstallFee.String()
		out.InstallFee = &s
	}
	for _, in := range p.Inputs {
		out.Inputs = append(out.Inputs, inputJSON{TypeID: uint32(in.Type), Quantity: u64(in.Quantity), ReservationHeld: in.ReservationHeld})
	}
	return out
}

// Encode is the wire form of the overview. Lists are never null.
func Encode(o industry.Overview) any {
	out := overviewJSON{PlansEnabled: o.PlansEnabled, Blueprints: []blueprintJSON{}, Plans: []planJSON{}}
	for _, b := range o.Blueprints {
		bj := blueprintJSON{ID: b.ID, BlueprintType: uint32(b.BlueprintType), ProductType: uint32(b.ProductType),
			Kind: b.Kind.String(), RunsRemaining: optU64(b.RunsRemaining), CommittedRuns: u64(b.CommittedRuns),
			ME: b.ME, TE: b.TE, RecipeVersion: b.RecipeVersion}
		if b.Owner != nil {
			s := u64(b.Owner.Get())
			bj.Owner = &s
		}
		out.Blueprints = append(out.Blueprints, bj)
	}
	for _, p := range o.Plans {
		out.Plans = append(out.Plans, plan(p))
	}
	return out
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	o, err := h.svc.Overview(r.Context(), a.Workspace())
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, Encode(o))
}

// deliverBody is the request: the quantity that arrived.
type deliverBody struct {
	Quantity *uint64 `json:"quantity"`
}

// decodeDeliver reads exactly one document with no field the API does not know, as the Rust API
// did.
func decodeDeliver(raw []byte) (uint64, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var body deliverBody
	if err := dec.Decode(&body); err != nil || body.Quantity == nil {
		return 0, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, false
	}
	return *body.Quantity, true
}

func (h *Handler) deliver(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	quantity, ok := decodeDeliver(raw)
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	p, err := h.svc.Deliver(r.Context(), a.Workspace(), r.PathValue("id"), quantity)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, plan(p))
}
