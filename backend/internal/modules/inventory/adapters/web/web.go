// Package web is the browser adapter of the inventory module: the stock routes under /api/v1/stock.
// The workspace comes from the authenticated session and from nothing in the request. Place ids,
// character ids, times and volumes are decimal text; an unknown amount is null, never 0. Every
// response is private. A failure the module did not classify is "unavailable" and never carries its
// cause.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// maxBody bounds a write request: a place, an item and a quantity, or a name of 80 characters.
const maxBody = 16 << 10

// Service is what the routes need from the stock console.
type Service interface {
	Overview(ctx context.Context, a actor.Actor) (application.Overview, error)
	AddManual(ctx context.Context, a actor.Actor, location uint64, t id.Type, quantity uint64) (application.ManualLine, error)
	UpdateManual(ctx context.Context, a actor.Actor, stockID string, quantity, expectedVersion uint64) (application.ManualLine, error)
	DeleteManual(ctx context.Context, a actor.Actor, stockID string, expectedVersion uint64) error
	SetAlias(ctx context.Context, a actor.Actor, location uint64, alias string) error
	ClearAlias(ctx context.Context, a actor.Actor, location uint64) error
	SetFloor(ctx context.Context, a actor.Actor, t id.Type, quantity uint64) error
}

var _ Service = (*application.Console)(nil)

// Handler serves the stock routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Service
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Service) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/stock", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "POST /api/v1/stock/manual", Handler: http.HandlerFunc(h.addManual)},
		{Pattern: "PUT /api/v1/stock/manual/{id}", Handler: http.HandlerFunc(h.updateManual)},
		{Pattern: "DELETE /api/v1/stock/manual/{id}", Handler: http.HandlerFunc(h.deleteManual)},
		{Pattern: "PUT /api/v1/stock/aliases/{location_id}", Handler: http.HandlerFunc(h.setAlias)},
		{Pattern: "DELETE /api/v1/stock/aliases/{location_id}", Handler: http.HandlerFunc(h.clearAlias)},
		{Pattern: "PUT /api/v1/stock/floors/{type_id}", Handler: http.HandlerFunc(h.setFloor)},
		{Pattern: "DELETE /api/v1/stock/floors/{type_id}", Handler: http.HandlerFunc(h.clearFloor)},
	}
}

func private(w http.ResponseWriter) {
	hd := w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
}

func write(w http.ResponseWriter, status int, body any) {
	private(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func noContent(w http.ResponseWriter) {
	private(w)
	w.WriteHeader(http.StatusNoContent)
}

func fail(w http.ResponseWriter, status int, code string) {
	write(w, status, map[string]string{"error": code})
}

func badRequest(w http.ResponseWriter) { fail(w, http.StatusBadRequest, "bad_request") }

// failure maps a use-case error to the documented answers.
func failure(w http.ResponseWriter, err error) {
	var invalid *domain.InvalidError
	switch {
	case errors.As(err, &invalid):
		// The text is one of the fixed, user-safe sentences of the module.
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": invalid.Message})
	case errors.Is(err, application.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, application.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	default:
		if !errors.Is(err, application.ErrUnavailable) {
			slog.Warn("stock route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

func text(v uint64) string { return strconv.FormatUint(v, 10) }

func millis(v int64) string { return strconv.FormatInt(v, 10) }

type lineJSON struct {
	Source          string  `json:"source"`
	CharacterID     *string `json:"character_id"`
	LocationID      string  `json:"location_id"`
	LocationClass   string  `json:"location_class"`
	LocationLabel   *string `json:"location_label"`
	HasAlias        bool    `json:"has_alias"`
	TypeID          uint32  `json:"type_id"`
	TypeName        *string `json:"type_name"`
	Eligible        uint64  `json:"eligible"`
	Assembled       uint64  `json:"assembled"`
	Fitted          uint64  `json:"fitted"`
	Hold            uint64  `json:"hold"`
	NonTransferable uint64  `json:"non_transferable"`
	Unresolved      uint64  `json:"unresolved"`
	Reserved        uint64  `json:"reserved"`
	Available       uint64  `json:"available"`
	Deficit         uint64  `json:"deficit"`
	Floor           uint64  `json:"floor"`
	EligibleChange  *int64  `json:"eligible_change"`
	Volume          *string `json:"eligible_volume_micro_m3"`
}

type snapshotJSON struct {
	CharacterID    string  `json:"character_id"`
	CommittedAt    string  `json:"committed_at_unix_ms"`
	ObservedAt     *string `json:"observed_at_unix_ms"`
	SkippedInvalid uint32  `json:"skipped_invalid"`
}

type manualJSON struct {
	ID            string  `json:"id"`
	LocationID    string  `json:"location_id"`
	LocationLabel *string `json:"location_label"`
	TypeID        uint32  `json:"type_id"`
	TypeName      *string `json:"type_name"`
	Quantity      uint64  `json:"quantity"`
	Author        string  `json:"author"`
	UpdatedAt     string  `json:"updated_at_unix_ms"`
	Version       uint64  `json:"version"`
}

type floorJSON struct {
	TypeID   uint32  `json:"type_id"`
	TypeName *string `json:"type_name"`
	Quantity uint64  `json:"quantity"`
}

type overviewJSON struct {
	Lines               []lineJSON     `json:"lines"`
	Snapshots           []snapshotJSON `json:"snapshots"`
	Manual              []manualJSON   `json:"manual"`
	Floors              []floorJSON    `json:"floors"`
	ReservationsEnabled bool           `json:"reservations_enabled"`
}

func manualOf(m application.ManualLine) manualJSON {
	return manualJSON{ID: m.ID, LocationID: text(m.LocationID), LocationLabel: m.LocationLabel, TypeID: uint32(m.TypeID), TypeName: m.TypeName,
		Quantity: m.Quantity, Author: m.Author, UpdatedAt: millis(int64(m.UpdatedAt)), Version: m.Version}
}

func overviewOf(o application.Overview) overviewJSON {
	out := overviewJSON{Lines: []lineJSON{}, Snapshots: []snapshotJSON{}, Manual: []manualJSON{}, Floors: []floorJSON{}, ReservationsEnabled: o.ReservationsEnabled}
	for _, l := range o.Lines {
		j := lineJSON{Source: "manual", LocationID: text(l.Key.LocationID), LocationClass: l.Class.String(), LocationLabel: l.LocationLabel, HasAlias: l.HasAlias,
			TypeID: uint32(l.Key.TypeID), TypeName: l.TypeName, Eligible: l.Eligible, Assembled: l.Assembled, Fitted: l.Fitted, Hold: l.Hold,
			NonTransferable: l.NonTransferable, Unresolved: l.Unresolved, Reserved: l.Reserved, Available: l.Available, Deficit: l.Deficit, Floor: l.Floor,
			EligibleChange: l.EligibleChange}
		if c, ok := l.Key.Source.Character(); ok {
			s := text(c.Get())
			j.Source, j.CharacterID = "character", &s
		}
		if l.VolumeMicroM3 != nil {
			s := text(*l.VolumeMicroM3)
			j.Volume = &s
		}
		out.Lines = append(out.Lines, j)
	}
	for _, s := range o.Snapshots {
		j := snapshotJSON{CharacterID: text(s.Character.Get()), CommittedAt: millis(int64(s.CommittedAt)), SkippedInvalid: s.SkippedInvalid}
		if s.ObservedAt != nil {
			v := millis(int64(*s.ObservedAt))
			j.ObservedAt = &v
		}
		out.Snapshots = append(out.Snapshots, j)
	}
	for _, m := range o.Manual {
		out.Manual = append(out.Manual, manualOf(m))
	}
	for _, f := range o.Floors {
		out.Floors = append(out.Floors, floorJSON{TypeID: uint32(f.TypeID), TypeName: f.TypeName, Quantity: f.Quantity})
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
	write(w, http.StatusOK, overviewOf(o))
}

// readBody reads the whole body within the limit and decodes it into v, answering 400 itself when
// it cannot. A field the module does not know is ignored, as it was before the port; a field that
// is missing is a pointer left nil, for the caller to refuse.
func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil || json.Unmarshal(raw, v) != nil {
		badRequest(w)
		return false
	}
	return true
}

func (h *Handler) addManual(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body struct {
		LocationID *string `json:"location_id"`
		TypeID     *uint32 `json:"type_id"`
		Quantity   *uint64 `json:"quantity"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.LocationID == nil || body.TypeID == nil || body.Quantity == nil {
		badRequest(w)
		return
	}
	loc, err := strconv.ParseUint(*body.LocationID, 10, 64)
	if err != nil {
		badRequest(w)
		return
	}
	line, err := h.svc.AddManual(r.Context(), a, loc, id.Type(*body.TypeID), *body.Quantity)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, manualOf(line))
}

func (h *Handler) updateManual(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	stockID := r.PathValue("id")
	if !domain.WellFormedStockID(stockID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body struct {
		Quantity *uint64 `json:"quantity"`
		Version  *uint64 `json:"version"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Quantity == nil || body.Version == nil {
		badRequest(w)
		return
	}
	line, err := h.svc.UpdateManual(r.Context(), a, stockID, *body.Quantity, *body.Version)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, manualOf(line))
}

func (h *Handler) deleteManual(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	stockID := r.PathValue("id")
	if !domain.WellFormedStockID(stockID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
	if err != nil {
		badRequest(w)
		return
	}
	if err := h.svc.DeleteManual(r.Context(), a, stockID, version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) setAlias(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	loc, err := strconv.ParseUint(r.PathValue("location_id"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body struct {
		Alias *string `json:"alias"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Alias == nil {
		badRequest(w)
		return
	}
	if err := h.svc.SetAlias(r.Context(), a, loc, *body.Alias); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) clearAlias(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	loc, err := strconv.ParseUint(r.PathValue("location_id"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.ClearAlias(r.Context(), a, loc); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) setFloor(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, err := strconv.ParseUint(r.PathValue("type_id"), 10, 32)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body struct {
		Quantity *uint64 `json:"quantity"`
	}
	if !readBody(w, r, &body) {
		return
	}
	if body.Quantity == nil {
		badRequest(w)
		return
	}
	if err := h.svc.SetFloor(r.Context(), a, id.Type(t), *body.Quantity); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) clearFloor(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, err := strconv.ParseUint(r.PathValue("type_id"), 10, 32)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.SetFloor(r.Context(), a, id.Type(t), 0); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}
