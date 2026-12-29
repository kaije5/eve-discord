// Package web is the browser adapter of contracts: /api/v1/obligations. The workspace comes from
// the authenticated session and from nothing in the request. Money and volumes travel as text
// (ISK hundredths, micro m3) so a browser number never rounds them; ids and times are text too.
// A failure is one of a few fixed answers that carry no cause.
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
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const maxBody = 64 << 10

// Console is what the routes need from the contracts use cases.
type Console interface {
	Overview(ctx context.Context, a actor.Actor) (application.Overview, error)
	AddManual(ctx context.Context, a actor.Actor, r application.ManualRequest) (application.ObligationView, error)
	SetManualStatus(ctx context.Context, a actor.Actor, id string, status application.ManualStatus, version uint64) error
	DeleteManual(ctx context.Context, a actor.Actor, id string, version uint64) error
	Acknowledge(ctx context.Context, a actor.Actor, id string, version uint64) error
}

// Handler serves the obligations routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Console
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Console) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/obligations", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "POST /api/v1/obligations/manual", Handler: http.HandlerFunc(h.addManual)},
		{Pattern: "PUT /api/v1/obligations/{id}", Handler: http.HandlerFunc(h.setStatus)},
		{Pattern: "DELETE /api/v1/obligations/{id}", Handler: http.HandlerFunc(h.deleteManual)},
		{Pattern: "POST /api/v1/obligations/{id}/acknowledge", Handler: http.HandlerFunc(h.acknowledge)},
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

func noContent(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// failure maps a use-case error to the documented answers. Anything unexpected is "unavailable"
// and never carries the cause. An Invalid error is one of the module's fixed, user-safe sentences.
func failure(w http.ResponseWriter, err error) {
	var invalid application.Invalid
	switch {
	case errors.Is(err, application.ErrNotFound), errors.Is(err, application.ErrDisabled):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, application.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	case errors.As(err, &invalid):
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": string(invalid)})
	default:
		if !errors.Is(err, application.ErrUnavailable) {
			slog.Warn("obligations route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

// ---- wire form of a view

type placeJSON struct {
	ID    string  `json:"id"`
	Label *string `json:"label"`
}

type itemJSON struct {
	TypeID   uint32  `json:"type_id"`
	TypeName *string `json:"type_name"`
	Quantity uint64  `json:"quantity"`
	Side     string  `json:"side"`
	Kind     string  `json:"kind"`
}

type lineJSON struct {
	TypeID         uint32      `json:"type_id"`
	TypeName       *string     `json:"type_name"`
	Quantity       uint64      `json:"quantity"`
	Side           string      `json:"side"`
	Basis          string      `json:"basis"`
	Status         string      `json:"status"`
	PricedQuantity uint64      `json:"priced_quantity"`
	Value          money.Price `json:"value"`
	LadderCut      bool        `json:"ladder_cut"`
	ObservedAt     *string     `json:"observed_at_unix_ms"`
}

type appraisalJSON struct {
	Lines              []lineJSON    `json:"lines"`
	ReceiveLiquidation money.Price   `json:"receive_liquidation"`
	GiveReplacement    money.Price   `json:"give_replacement"`
	IskIn              money.Price   `json:"isk_in"`
	IskOut             money.Price   `json:"isk_out"`
	Complete           bool          `json:"complete"`
	NetEstimate        *money.Amount `json:"net_estimate"`
}

type stockJSON struct {
	TypeID    uint32  `json:"type_id"`
	TypeName  *string `json:"type_name"`
	Needed    uint64  `json:"needed"`
	Available *uint64 `json:"available"`
}

type evidenceJSON struct {
	Kind        string `json:"kind"`
	ActorID     string `json:"actor_id"`
	At          string `json:"at_unix_ms"`
	FirstSeenAt string `json:"first_seen_at_unix_ms"`
}

type obligationJSON struct {
	ID               string         `json:"id"`
	Origin           string         `json:"origin"`
	Kind             string         `json:"kind"`
	Role             *string        `json:"role"`
	Phase            string         `json:"phase"`
	Title            string         `json:"title"`
	CharacterID      *string        `json:"character_id"`
	ContractID       *string        `json:"contract_id"`
	Start            *placeJSON     `json:"start"`
	End              *placeJSON     `json:"end"`
	IskIn            money.Price    `json:"isk_in"`
	IskOut           money.Price    `json:"isk_out"`
	Collateral       money.Price    `json:"collateral"`
	VolumeMicroM3    *string        `json:"volume_micro_m3"`
	DeadlineAt       *string        `json:"deadline_at_unix_ms"`
	IssuedAt         *string        `json:"issued_at_unix_ms"`
	AcceptedAt       *string        `json:"accepted_at_unix_ms"`
	CompletedAt      *string        `json:"completed_at_unix_ms"`
	ItemsState       string         `json:"items_state"`
	Items            []itemJSON     `json:"items"`
	Appraisal        *appraisalJSON `json:"appraisal"`
	AppraisalNote    *string        `json:"appraisal_note"`
	Stock            []stockJSON    `json:"stock"`
	Evidence         []evidenceJSON `json:"evidence"`
	EvidenceConflict bool           `json:"evidence_conflict"`
	Vanished         bool           `json:"vanished"`
	Reconciliation   string         `json:"reconciliation"`
	Version          uint64         `json:"version"`
	UpdatedAt        string         `json:"updated_at_unix_ms"`
}

type sourceJSON struct {
	CharacterID    string  `json:"character_id"`
	CommittedAt    string  `json:"committed_at_unix_ms"`
	ObservedAt     *string `json:"observed_at_unix_ms"`
	SkippedInvalid uint32  `json:"skipped_invalid"`
	SkippedOther   uint32  `json:"skipped_other"`
}

type overviewJSON struct {
	Obligations            []obligationJSON `json:"obligations"`
	Sources                []sourceJSON     `json:"sources"`
	ImportsEnabled         bool             `json:"imports_enabled"`
	RemindersEnabled       bool             `json:"reminders_enabled"`
	CommittedVolumeMicroM3 string           `json:"committed_volume_micro_m3"`
}

func ms(t clock.Millis) string { return strconv.FormatInt(int64(t), 10) }

func optMs(t *clock.Millis) *string {
	if t == nil {
		return nil
	}
	s := ms(*t)
	return &s
}

func optUint(v *uint64) *string {
	if v == nil {
		return nil
	}
	s := strconv.FormatUint(*v, 10)
	return &s
}

func place(p *application.PlaceView) *placeJSON {
	if p == nil {
		return nil
	}
	return &placeJSON{ID: strconv.FormatUint(p.ID, 10), Label: p.Label}
}

func appraisal(a *application.AppraisalView) *appraisalJSON {
	if a == nil {
		return nil
	}
	out := &appraisalJSON{Lines: []lineJSON{}, ReceiveLiquidation: a.ReceiveLiquidation, GiveReplacement: a.GiveReplacement,
		IskIn: a.IskIn, IskOut: a.IskOut, Complete: a.Complete, NetEstimate: a.NetEstimate}
	for _, l := range a.Lines {
		out.Lines = append(out.Lines, lineJSON{TypeID: uint32(l.Type), TypeName: l.TypeName, Quantity: l.Quantity, Side: l.Side,
			Basis: l.Basis, Status: l.Status, PricedQuantity: l.PricedQuantity, Value: l.Value, LadderCut: l.LadderCut,
			ObservedAt: optMs(l.ObservedAt)})
	}
	return out
}

func obligation(o application.ObligationView) obligationJSON {
	out := obligationJSON{ID: o.ID, Origin: o.Origin, Kind: o.Kind, Role: o.Role, Phase: o.Phase, Title: o.Title,
		ContractID: optUint(o.ContractID), Start: place(o.Start), End: place(o.End), IskIn: o.IskIn, IskOut: o.IskOut,
		Collateral: o.Collateral, VolumeMicroM3: optUint(o.VolumeMicroM3), DeadlineAt: optMs(o.DeadlineAt), IssuedAt: optMs(o.IssuedAt),
		AcceptedAt: optMs(o.AcceptedAt), CompletedAt: optMs(o.CompletedAt), ItemsState: o.ItemsState, Items: []itemJSON{},
		Appraisal: appraisal(o.Appraisal), Stock: []stockJSON{}, Evidence: []evidenceJSON{}, EvidenceConflict: o.EvidenceConflict,
		Vanished: o.Vanished, Reconciliation: o.Reconciliation, Version: o.Version, UpdatedAt: ms(o.UpdatedAt)}
	if o.Character != nil {
		c := strconv.FormatUint(o.Character.Get(), 10)
		out.CharacterID = &c
	}
	if o.AppraisalNote != "" {
		n := o.AppraisalNote
		out.AppraisalNote = &n
	}
	for _, i := range o.Items {
		out.Items = append(out.Items, itemJSON{TypeID: uint32(i.Type), TypeName: i.TypeName, Quantity: i.Quantity, Side: i.Side, Kind: i.Kind})
	}
	for _, s := range o.Stock {
		out.Stock = append(out.Stock, stockJSON{TypeID: uint32(s.Type), TypeName: s.TypeName, Needed: s.Needed, Available: s.Available})
	}
	for _, e := range o.Evidence {
		out.Evidence = append(out.Evidence, evidenceJSON{Kind: e.Kind, ActorID: strconv.FormatUint(e.Actor, 10), At: ms(e.At), FirstSeenAt: ms(e.FirstSeenAt)})
	}
	return out
}

// Encode is the wire form of an overview. Lists are never null.
func Encode(o application.Overview) any {
	out := overviewJSON{Obligations: []obligationJSON{}, Sources: []sourceJSON{}, ImportsEnabled: o.ImportsEnabled,
		RemindersEnabled: o.RemindersEnabled, CommittedVolumeMicroM3: strconv.FormatUint(o.CommittedVolumeMicroM3, 10)}
	for _, ob := range o.Obligations {
		out.Obligations = append(out.Obligations, obligation(ob))
	}
	for _, s := range o.Sources {
		out.Sources = append(out.Sources, sourceJSON{CharacterID: strconv.FormatUint(s.Character.Get(), 10), CommittedAt: ms(s.CommittedAt),
			ObservedAt: optMs(s.ObservedAt), SkippedInvalid: s.SkippedInvalid, SkippedOther: s.SkippedOther})
	}
	return out
}

// ---- requests

// decode reads exactly one JSON object with no unknown member and nothing after it.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// idOK: obligation ids are 32 lowercase hex characters; anything else cannot exist.
func idOK(raw string) bool {
	if len(raw) != 32 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

type itemBody struct {
	TypeID   *uint32 `json:"type_id"`
	Quantity *uint64 `json:"quantity"`
	Give     *bool   `json:"give"`
}

type manualBody struct {
	Kind            *string    `json:"kind"`
	Title           *string    `json:"title"`
	StartLocationID *string    `json:"start_location_id"`
	EndLocationID   *string    `json:"end_location_id"`
	IskIn           *string    `json:"isk_in"`
	IskOut          *string    `json:"isk_out"`
	Collateral      *string    `json:"collateral"`
	VolumeM3        *string    `json:"volume_m3"`
	ExpiresAt       *string    `json:"expires_at_unix_ms"`
	Items           []itemBody `json:"items"`
}

func orZero(s *string) string {
	if s == nil {
		return "0"
	}
	return *s
}

func optPlace(s *string) (*uint64, bool) {
	if s == nil {
		return nil, true
	}
	v, err := strconv.ParseUint(*s, 10, 64)
	if err != nil {
		return nil, false
	}
	return &v, true
}

func (b manualBody) request() (application.ManualRequest, bool) {
	if b.Kind == nil || b.Title == nil {
		return application.ManualRequest{}, false
	}
	start, ok1 := optPlace(b.StartLocationID)
	end, ok2 := optPlace(b.EndLocationID)
	if !ok1 || !ok2 {
		return application.ManualRequest{}, false
	}
	var expires *clock.Millis
	if b.ExpiresAt != nil {
		v, err := strconv.ParseInt(*b.ExpiresAt, 10, 64)
		if err != nil {
			return application.ManualRequest{}, false
		}
		m := clock.Millis(v)
		expires = &m
	}
	items := make([]application.ManualItemRequest, 0, len(b.Items))
	for _, i := range b.Items {
		if i.TypeID == nil || i.Quantity == nil || i.Give == nil {
			return application.ManualRequest{}, false
		}
		items = append(items, application.ManualItemRequest{Type: *i.TypeID, Quantity: *i.Quantity, Give: *i.Give})
	}
	return application.ManualRequest{Kind: *b.Kind, Title: *b.Title, StartLocationID: start, EndLocationID: end,
		IskIn: orZero(b.IskIn), IskOut: orZero(b.IskOut), Collateral: orZero(b.Collateral), VolumeM3: b.VolumeM3,
		ExpiresAt: expires, Items: items}, true
}

// ---- handlers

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

func (h *Handler) addManual(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body manualBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	req, ok := body.request()
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	v, err := h.svc.AddManual(r.Context(), a, req)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, obligation(v))
}

type statusBody struct {
	Status  *string `json:"status"`
	Version *uint64 `json:"version"`
}

type versionBody struct {
	Version *uint64 `json:"version"`
}

func (h *Handler) setStatus(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	oid := r.PathValue("id")
	if !idOK(oid) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body statusBody
	if !decode(w, r, &body) || body.Status == nil || body.Version == nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	var status application.ManualStatus
	switch *body.Status {
	case "open":
		status = application.ManualOpen
	case "done":
		status = application.ManualDone
	case "cancelled":
		status = application.ManualCancelled
	default:
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if err := h.svc.SetManualStatus(r.Context(), a, oid, status, *body.Version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) deleteManual(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	oid := r.PathValue("id")
	if !idOK(oid) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if err := h.svc.DeleteManual(r.Context(), a, oid, version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) acknowledge(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	oid := r.PathValue("id")
	if !idOK(oid) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body versionBody
	if !decode(w, r, &body) || body.Version == nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if err := h.svc.Acknowledge(r.Context(), a, oid, *body.Version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}
