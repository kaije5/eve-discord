// Package web is the browser adapter of finance: the routes under /api/v1/finance (ADR 0036). The
// workspace comes from the authenticated session and from nothing in the request. Money, quantities
// that can exceed a browser number, ids and times travel as text, so nothing rounds them; times use
// *_unix_ms keys. Imported records are read-only here; only manual ones can be removed.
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

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// maxBody bounds what a record request may carry: a few numbers and an 80 character note.
const maxBody = 64 << 10

// Service is what the routes need from the finance use cases.
type Service interface {
	Overview(ctx context.Context, a actor.Actor) (application.Overview, error)
	AddLot(ctx context.Context, a actor.Actor, r application.LotRequest) (string, error)
	AddSale(ctx context.Context, a actor.Actor, r application.SaleRequest) (string, error)
	AddTransfer(ctx context.Context, a actor.Actor, r application.TransferRequest) (string, error)
	Classify(ctx context.Context, a actor.Actor, rec application.Record, recordID, category string, expectedVersion uint64) error
	SetSaleFees(ctx context.Context, a actor.Actor, recordID, fees string, expectedVersion uint64) error
	Delete(ctx context.Context, a actor.Actor, rec application.Record, recordID string) error
}

var _ Service = (*application.Service)(nil)

// Handler serves the finance routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Service
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Service) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/finance", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "POST /api/v1/finance/lots", Handler: http.HandlerFunc(h.addLot)},
		{Pattern: "POST /api/v1/finance/sales", Handler: http.HandlerFunc(h.addSale)},
		{Pattern: "POST /api/v1/finance/transfers", Handler: http.HandlerFunc(h.addTransfer)},
		{Pattern: "PUT /api/v1/finance/sales/{id}/fees", Handler: http.HandlerFunc(h.setFees)},
		{Pattern: "DELETE /api/v1/finance/{kind}/{id}", Handler: http.HandlerFunc(h.remove)},
		{Pattern: "PUT /api/v1/finance/{kind}/{id}/category", Handler: http.HandlerFunc(h.classify)},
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
	var invalid *application.InvalidError
	switch {
	case errors.As(err, &invalid):
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": invalid.Message})
	case errors.Is(err, application.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, application.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	default:
		if !errors.Is(err, application.ErrUnavailable) {
			slog.Warn("finance route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

func noContent(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// ---- the overview ----------------------------------------------------------------------------

func signed(v int64) string    { return strconv.FormatInt(v, 10) }
func unsigned(v uint64) string { return strconv.FormatUint(v, 10) }
func millis(v clock.Millis) string {
	return strconv.FormatInt(int64(v), 10)
}

func optSigned(v *int64) *string {
	if v == nil {
		return nil
	}
	s := signed(*v)
	return &s
}

func optUnsigned(v *uint64) *string {
	if v == nil {
		return nil
	}
	s := unsigned(*v)
	return &s
}

type saleJSON struct {
	ID              string  `json:"id"`
	Origin          string  `json:"origin"`
	TypeID          uint32  `json:"type_id"`
	Quantity        string  `json:"quantity"`
	UnitPrice       string  `json:"unit_price"`
	Gross           string  `json:"gross"`
	Fees            *string `json:"fees"`
	Basis           string  `json:"basis"`
	UnknownQuantity string  `json:"unknown_quantity"`
	Status          string  `json:"status"`
	Reason          *string `json:"reason"`
	Profit          *string `json:"profit"`
	Category        string  `json:"category"`
	CharacterID     *string `json:"character_id"`
	SoldAt          string  `json:"sold_at_unix_ms"`
	Version         uint64  `json:"version"`
}

type lotJSON struct {
	ID          string  `json:"id"`
	Origin      string  `json:"origin"`
	TypeID      uint32  `json:"type_id"`
	Quantity    string  `json:"quantity"`
	Remaining   string  `json:"remaining"`
	UnitCost    *string `json:"unit_cost"`
	Fees        string  `json:"fees"`
	Category    string  `json:"category"`
	CharacterID *string `json:"character_id"`
	AcquiredAt  string  `json:"acquired_at_unix_ms"`
	Version     uint64  `json:"version"`
}

type transferJSON struct {
	ID            string  `json:"id"`
	Kind          string  `json:"kind"`
	FromCharacter string  `json:"from_character"`
	ToCharacter   string  `json:"to_character"`
	TypeID        *uint32 `json:"type_id"`
	Quantity      *string `json:"quantity"`
	Amount        *string `json:"amount"`
	MovedAt       string  `json:"moved_at_unix_ms"`
}

type sourceJSON struct {
	CharacterID    string  `json:"character_id"`
	CommittedAt    string  `json:"committed_at_unix_ms"`
	ObservedAt     *string `json:"observed_at_unix_ms"`
	SkippedInvalid uint32  `json:"skipped_invalid"`
	SkippedOther   uint32  `json:"skipped_other"`
}

type overviewJSON struct {
	Sales                     []saleJSON     `json:"sales"`
	Lots                      []lotJSON      `json:"lots"`
	Transfers                 []transferJSON `json:"transfers"`
	Sources                   []sourceJSON   `json:"sources"`
	RealizedTotal             string         `json:"realized_total"`
	UnresolvedGross           string         `json:"unresolved_gross"`
	UnresolvedSales           uint32         `json:"unresolved_sales"`
	UnsoldCost                string         `json:"unsold_cost"`
	UnsoldCostUnknownQuantity string         `json:"unsold_cost_unknown_quantity"`
	ImportsEnabled            bool           `json:"imports_enabled"`
}

func render(o application.Overview) overviewJSON {
	out := overviewJSON{
		Sales: []saleJSON{}, Lots: []lotJSON{}, Transfers: []transferJSON{}, Sources: []sourceJSON{},
		RealizedTotal: signed(o.RealizedTotal), UnresolvedGross: signed(o.UnresolvedGross), UnresolvedSales: o.UnresolvedSales,
		UnsoldCost: signed(o.UnsoldCost), UnsoldCostUnknownQuantity: unsigned(o.UnsoldCostUnknownQuantity),
		ImportsEnabled: o.ImportsEnabled,
	}
	for _, s := range o.Sales {
		out.Sales = append(out.Sales, saleJSON{ID: s.ID, Origin: s.Origin, TypeID: s.TypeID, Quantity: unsigned(s.Quantity),
			UnitPrice: signed(s.UnitPrice), Gross: signed(s.Gross), Fees: optSigned(s.Fees), Basis: signed(s.Basis),
			UnknownQuantity: unsigned(s.UnknownQuantity), Status: s.Status, Reason: s.Reason, Profit: optSigned(s.Profit),
			Category: s.Category, CharacterID: s.CharacterID, SoldAt: millis(s.SoldAt), Version: s.Version})
	}
	for _, l := range o.Lots {
		out.Lots = append(out.Lots, lotJSON{ID: l.ID, Origin: l.Origin, TypeID: l.TypeID, Quantity: unsigned(l.Quantity),
			Remaining: unsigned(l.Remaining), UnitCost: optSigned(l.UnitCost), Fees: signed(l.Fees), Category: l.Category,
			CharacterID: l.CharacterID, AcquiredAt: millis(l.AcquiredAt), Version: l.Version})
	}
	for _, t := range o.Transfers {
		out.Transfers = append(out.Transfers, transferJSON{ID: t.ID, Kind: t.Kind, FromCharacter: t.FromCharacter,
			ToCharacter: t.ToCharacter, TypeID: t.TypeID, Quantity: optUnsigned(t.Quantity), Amount: optSigned(t.Amount),
			MovedAt: millis(t.MovedAt)})
	}
	for _, s := range o.Sources {
		src := sourceJSON{CharacterID: s.CharacterID, CommittedAt: millis(s.CommittedAt), SkippedInvalid: s.SkippedInvalid,
			SkippedOther: s.SkippedOther}
		if s.ObservedAt != nil {
			v := millis(*s.ObservedAt)
			src.ObservedAt = &v
		}
		out.Sources = append(out.Sources, src)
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
	write(w, http.StatusOK, render(o))
}

// ---- request bodies --------------------------------------------------------------------------

// field is one JSON member that can be absent, null or a value; the three differ for the fields
// that have a default and for the ones that are required.
type field[T any] struct {
	set   bool
	null  bool
	value T
}

func (f *field[T]) UnmarshalJSON(b []byte) error {
	f.set = true
	if string(bytes.TrimSpace(b)) == "null" {
		f.null = true
		return nil
	}
	return json.Unmarshal(b, &f.value)
}

// required is the value of a member that must be present and not null.
func (f field[T]) required() (T, bool) { return f.value, f.set && !f.null }

// optional is the value of a member that may be absent or null.
func (f field[T]) optional() *T {
	if !f.set || f.null {
		return nil
	}
	v := f.value
	return &v
}

// withDefault is the value of a member that falls back when absent; an explicit null is refused.
func (f field[T]) withDefault(def T) (T, bool) {
	switch {
	case !f.set:
		return def, true
	case f.null:
		return def, false
	}
	return f.value, true
}

// decode reads exactly one JSON object with no unknown member and nothing after it.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return true
}

// textNumber reads an optional text-encoded number; ok is false for text that is no number.
func textNumber[T any](f field[string], parse func(string) (T, error)) (*T, bool) {
	text := f.optional()
	if text == nil {
		return nil, true
	}
	v, err := parse(*text)
	if err != nil {
		return nil, false
	}
	return &v, true
}

func parseUint(s string) (uint64, error) { return strconv.ParseUint(s, 10, 64) }
func parseMillis(s string) (clock.Millis, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	return clock.Millis(v), err
}

type lotBody struct {
	TypeID     field[uint32] `json:"type_id"`
	Quantity   field[uint64] `json:"quantity"`
	UnitCost   field[string] `json:"unit_cost"`
	Fees       field[string] `json:"fees"`
	Character  field[string] `json:"character_id"`
	Location   field[string] `json:"location_id"`
	AcquiredAt field[string] `json:"acquired_at_unix_ms"`
	Category   field[string] `json:"category"`
	Note       field[string] `json:"note"`
}

func (b lotBody) request() (application.LotRequest, bool) {
	typeID, ok1 := b.TypeID.required()
	quantity, ok2 := b.Quantity.required()
	fees, ok3 := b.Fees.withDefault("0")
	category, ok4 := b.Category.withDefault("unclassified")
	note, ok5 := b.Note.withDefault("")
	character, ok6 := textNumber(b.Character, parseUint)
	location, ok7 := textNumber(b.Location, parseUint)
	at, ok8 := textNumber(b.AcquiredAt, parseMillis)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8) {
		return application.LotRequest{}, false
	}
	return application.LotRequest{TypeID: typeID, Quantity: quantity, UnitCost: b.UnitCost.optional(), Fees: fees,
		CharacterID: character, LocationID: location, AcquiredAt: at, Category: category, Note: note}, true
}

type saleBody struct {
	TypeID    field[uint32] `json:"type_id"`
	Quantity  field[uint64] `json:"quantity"`
	UnitPrice field[string] `json:"unit_price"`
	Fees      field[string] `json:"fees"`
	Character field[string] `json:"character_id"`
	Location  field[string] `json:"location_id"`
	SoldAt    field[string] `json:"sold_at_unix_ms"`
	Category  field[string] `json:"category"`
	Note      field[string] `json:"note"`
}

func (b saleBody) request() (application.SaleRequest, bool) {
	typeID, ok1 := b.TypeID.required()
	quantity, ok2 := b.Quantity.required()
	price, ok3 := b.UnitPrice.required()
	category, ok4 := b.Category.withDefault("unclassified")
	note, ok5 := b.Note.withDefault("")
	character, ok6 := textNumber(b.Character, parseUint)
	location, ok7 := textNumber(b.Location, parseUint)
	at, ok8 := textNumber(b.SoldAt, parseMillis)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8) {
		return application.SaleRequest{}, false
	}
	return application.SaleRequest{TypeID: typeID, Quantity: quantity, UnitPrice: price, Fees: b.Fees.optional(),
		CharacterID: character, LocationID: location, SoldAt: at, Category: category, Note: note}, true
}

type transferBody struct {
	Kind     field[string] `json:"kind"`
	From     field[string] `json:"from_character"`
	To       field[string] `json:"to_character"`
	TypeID   field[uint32] `json:"type_id"`
	Quantity field[uint64] `json:"quantity"`
	Amount   field[string] `json:"amount"`
	MovedAt  field[string] `json:"moved_at_unix_ms"`
	Note     field[string] `json:"note"`
}

func (b transferBody) request() (application.TransferRequest, bool) {
	kind, ok1 := b.Kind.required()
	from, ok2 := b.From.required()
	to, ok3 := b.To.required()
	note, ok4 := b.Note.withDefault("")
	fromID, err5 := parseUint(from)
	toID, err6 := parseUint(to)
	at, ok7 := textNumber(b.MovedAt, parseMillis)
	if !(ok1 && ok2 && ok3 && ok4 && err5 == nil && err6 == nil && ok7) {
		return application.TransferRequest{}, false
	}
	return application.TransferRequest{Kind: kind, FromCharacter: fromID, ToCharacter: toID, TypeID: b.TypeID.optional(),
		Quantity: b.Quantity.optional(), Amount: b.Amount.optional(), MovedAt: at, Note: note}, true
}

// ---- the mutations ---------------------------------------------------------------------------

func (h *Handler) addLot(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body lotBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	req, ok := body.request()
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	created(w, func() (string, error) { return h.svc.AddLot(r.Context(), a, req) })
}

func (h *Handler) addSale(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body saleBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	req, ok := body.request()
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	created(w, func() (string, error) { return h.svc.AddSale(r.Context(), a, req) })
}

func (h *Handler) addTransfer(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var body transferBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	req, ok := body.request()
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	created(w, func() (string, error) { return h.svc.AddTransfer(r.Context(), a, req) })
}

func created(w http.ResponseWriter, add func() (string, error)) {
	recordID, err := add()
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, map[string]string{"id": recordID})
}

// idOK: record ids are 32 lowercase hex characters; anything else cannot exist.
func idOK(raw string) bool {
	if len(raw) != 32 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

type categoryBody struct {
	Category field[string] `json:"category"`
	Version  field[uint64] `json:"version"`
}

func (h *Handler) classify(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	rec, known := application.ParseRecord(r.PathValue("kind"))
	recordID := r.PathValue("id")
	if !known || !idOK(recordID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body categoryBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	category, ok1 := body.Category.required()
	version, ok2 := body.Version.required()
	if !ok1 || !ok2 {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if err := h.svc.Classify(r.Context(), a, rec, recordID, category, version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

type feesBody struct {
	Fees    field[string] `json:"fees"`
	Version field[uint64] `json:"version"`
}

func (h *Handler) setFees(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	recordID := r.PathValue("id")
	if !idOK(recordID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var body feesBody
	if !decode(w, r, &body) {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	fees, ok1 := body.Fees.required()
	version, ok2 := body.Version.required()
	if !ok1 || !ok2 {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if err := h.svc.SetSaleFees(r.Context(), a, recordID, fees, version); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}

func (h *Handler) remove(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	rec, known := application.ParseRecord(r.PathValue("kind"))
	recordID := r.PathValue("id")
	if !known || !idOK(recordID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.Delete(r.Context(), a, rec, recordID); err != nil {
		failure(w, err)
		return
	}
	noContent(w)
}
