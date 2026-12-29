// Package web is the browser adapter of logistics: /api/v1/trips and /api/v1/trip-lines. The
// workspace comes from the authenticated session and from nothing in the request; a trip, hold or
// line id only names a row and is checked against that workspace by the use cases. Volumes,
// ids and times that can exceed a browser's safe integers travel as text. A failure is one of a
// few fixed answers that carry no cause.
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
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const maxBody = 64 << 10

// Console is what the routes need from the trip use cases.
type Console interface {
	List(ctx context.Context, a actor.Actor) ([]application.TripSummary, error)
	Get(ctx context.Context, a actor.Actor, trip string) (application.TripView, error)
	Create(ctx context.Context, a actor.Actor, n application.NewTrip) (application.TripView, error)
	Edit(ctx context.Context, a actor.Actor, trip string, version uint64, e application.TripEdit) (application.TripView, error)
	AddHold(ctx context.Context, a actor.Actor, trip string, version uint64, h application.HoldSpec) (application.TripView, error)
	RemoveHold(ctx context.Context, a actor.Actor, trip string, version uint64, hold string) (application.TripView, error)
	ReportExit(ctx context.Context, a actor.Actor, trip string, version uint64, r application.ExitReport) (application.TripView, error)
	AddLine(ctx context.Context, a actor.Actor, trip string, version uint64, l application.NewLine) (application.TripView, error)
	RemoveLine(ctx context.Context, a actor.Actor, trip string, version uint64, line string) (application.TripView, error)
	Allocate(ctx context.Context, a actor.Actor, trip string, version uint64) (application.TripView, error)
	Cancel(ctx context.Context, a actor.Actor, trip string, version uint64) (application.TripView, error)
	Suggestions(ctx context.Context, a actor.Actor, trip string) ([]application.Suggestion, error)
	Collect(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch application.Channel) (application.TripView, error)
	Deliver(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch application.Channel) (application.TripView, error)
	Resolve(ctx context.Context, a actor.Actor, line string, expected, target uint64, lost bool, ch application.Channel) (application.TripView, error)
}

// Handler serves the trip routes.
type Handler struct {
	auth webauth.Authenticator
	svc  Console
}

// New builds the handler.
func New(auth webauth.Authenticator, svc Console) *Handler { return &Handler{auth: auth, svc: svc} }

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "GET /api/v1/trips", Handler: http.HandlerFunc(h.list)},
		{Pattern: "POST /api/v1/trips", Handler: http.HandlerFunc(h.create)},
		{Pattern: "GET /api/v1/trips/{id}", Handler: http.HandlerFunc(h.get)},
		{Pattern: "PUT /api/v1/trips/{id}", Handler: http.HandlerFunc(h.edit)},
		{Pattern: "POST /api/v1/trips/{id}/holds", Handler: http.HandlerFunc(h.addHold)},
		{Pattern: "DELETE /api/v1/trips/{id}/holds/{hold}", Handler: http.HandlerFunc(h.removeHold)},
		{Pattern: "PUT /api/v1/trips/{id}/exit", Handler: http.HandlerFunc(h.reportExit)},
		{Pattern: "POST /api/v1/trips/{id}/lines", Handler: http.HandlerFunc(h.addLine)},
		{Pattern: "DELETE /api/v1/trips/{id}/lines/{line}", Handler: http.HandlerFunc(h.removeLine)},
		{Pattern: "POST /api/v1/trips/{id}/allocate", Handler: http.HandlerFunc(h.allocate)},
		{Pattern: "POST /api/v1/trips/{id}/cancel", Handler: http.HandlerFunc(h.cancel)},
		{Pattern: "GET /api/v1/trips/{id}/suggestions", Handler: http.HandlerFunc(h.suggestions)},
		{Pattern: "POST /api/v1/trip-lines/{line}/collect", Handler: http.HandlerFunc(h.step(stepCollect))},
		{Pattern: "POST /api/v1/trip-lines/{line}/deliver", Handler: http.HandlerFunc(h.step(stepDeliver))},
		{Pattern: "POST /api/v1/trip-lines/{line}/resolve", Handler: http.HandlerFunc(h.step(stepResolve))},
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

func badRequest(w http.ResponseWriter) { fail(w, http.StatusBadRequest, "bad_request") }
func notFound(w http.ResponseWriter)   { fail(w, http.StatusNotFound, "not_found") }

// failure maps a use-case error to the documented answers. The texts of Invalid and Blocked are
// the module's fixed, user-safe sentences; everything unexpected is "unavailable" with no cause.
func failure(w http.ResponseWriter, err error) {
	var (
		invalid application.Invalid
		blocked application.Blocked
		fits    *application.DoesNotFit
		short   *application.Insufficient
	)
	switch {
	case errors.Is(err, application.ErrNotFound):
		notFound(w)
	case errors.Is(err, application.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	case errors.Is(err, application.ErrPaused):
		fail(w, http.StatusConflict, "paused")
	case errors.As(err, &invalid):
		write(w, http.StatusBadRequest, map[string]any{"error": "rejected", "message": string(invalid)})
	case errors.As(err, &blocked):
		write(w, http.StatusUnprocessableEntity, map[string]any{"error": "blocked", "message": string(blocked)})
	case errors.As(err, &fits):
		write(w, http.StatusUnprocessableEntity, map[string]any{"error": "does_not_fit", "fits": fits.Fits})
	case errors.As(err, &short):
		write(w, http.StatusUnprocessableEntity, map[string]any{"error": "insufficient", "available": short.Available})
	default:
		if !errors.Is(err, application.ErrUnavailable) {
			slog.Warn("trips route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

// ---- wire form of a view

type noteJSON struct {
	GateJumps         *uint32 `json:"gate_jumps"`
	WormholeCrossings *uint32 `json:"wormhole_crossings"`
}

type exitJSON struct {
	Label      string `json:"label"`
	Kind       string `json:"kind"`
	ReportedAt string `json:"reported_at_unix_ms"`
	State      string `json:"state"`
}

type holdJSON struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	CapacityMicroM3   string    `json:"capacity_micro_m3"`
	Accepted          *[]uint32 `json:"accepted"`
	UsedOutboundMicro string    `json:"used_outbound_micro_m3"`
	UsedReturnMicro   string    `json:"used_return_micro_m3"`
}

type sourceJSON struct {
	Kind        string  `json:"kind"`
	CharacterID *string `json:"character_id"`
	LocationID  string  `json:"location_id"`
}

type lineJSON struct {
	ID             string      `json:"id"`
	Leg            string      `json:"leg"`
	TypeID         uint32      `json:"type_id"`
	TypeName       *string     `json:"type_name"`
	Quantity       uint64      `json:"quantity"`
	HoldID         string      `json:"hold_id"`
	LoadedVolume   string      `json:"loaded_volume_micro_m3"`
	Source         *sourceJSON `json:"source"`
	RequirementRef string      `json:"requirement_ref"`
	ValueLimit     *string     `json:"value_limit_hundredths"`
	Allocated      bool        `json:"allocated"`
	Collected      uint64      `json:"collected"`
	Delivered      uint64      `json:"delivered"`
	Returned       uint64      `json:"returned"`
	Lost           uint64      `json:"lost"`
	InCustody      uint64      `json:"in_custody"`
}

type eventJSON struct {
	At         string `json:"at_unix_ms"`
	Kind       string `json:"kind"`
	TypeID     uint32 `json:"type_id"`
	Quantity   uint64 `json:"quantity"`
	TotalAfter uint64 `json:"total_after"`
	Channel    string `json:"channel"`
}

type tripJSON struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Version         uint64      `json:"version"`
	Phase           string      `json:"phase"`
	CustodyOpen     bool        `json:"custody_open"`
	Origin          string      `json:"origin"`
	Destination     string      `json:"destination"`
	Outbound        noteJSON    `json:"outbound"`
	Inbound         noteJSON    `json:"inbound"`
	Exit            *exitJSON   `json:"exit"`
	Holds           []holdJSON  `json:"holds"`
	Lines           []lineJSON  `json:"lines"`
	History         []eventJSON `json:"history"`
	DispatchEnabled bool        `json:"dispatch_enabled"`
}

func text(n uint64) string { return strconv.FormatUint(n, 10) }

func source(g inventory.GroupKey) sourceJSON {
	s := sourceJSON{Kind: "manual", LocationID: text(g.LocationID)}
	if c, ok := g.Source.Character(); ok {
		id := text(c.Get())
		s.Kind, s.CharacterID = "character", &id
	}
	return s
}

func trip(t application.TripView) tripJSON {
	out := tripJSON{ID: t.ID, Name: t.Name, Version: t.Version, Phase: string(t.Phase), CustodyOpen: t.CustodyOpen,
		Origin: t.OriginLabel, Destination: t.DestinationLabel,
		Outbound: noteJSON(t.Outbound), Inbound: noteJSON(t.Inbound),
		Holds: make([]holdJSON, 0, len(t.Holds)), Lines: make([]lineJSON, 0, len(t.Lines)),
		History: make([]eventJSON, 0, len(t.History)), DispatchEnabled: t.DispatchEnabled}
	if e := t.Exit; e != nil {
		out.Exit = &exitJSON{Label: e.Label, Kind: string(e.Kind), ReportedAt: strconv.FormatInt(int64(e.ReportedAt), 10), State: string(e.State)}
	}
	for _, h := range t.Holds {
		j := holdJSON{ID: h.ID, Name: h.Name, CapacityMicroM3: text(h.CapacityMicroM3),
			UsedOutboundMicro: text(h.UsedOutboundMicroM3), UsedReturnMicro: text(h.UsedReturnMicroM3)}
		if h.Specialised {
			list := make([]uint32, 0, len(h.Accepted))
			for _, a := range h.Accepted {
				list = append(list, uint32(a))
			}
			j.Accepted = &list
		}
		out.Holds = append(out.Holds, j)
	}
	for _, l := range t.Lines {
		j := lineJSON{ID: l.ID, Leg: string(l.Leg), TypeID: uint32(l.TypeID), TypeName: l.TypeName, Quantity: l.Quantity,
			HoldID: l.HoldID, LoadedVolume: text(l.LoadedVolumeMicroM3), RequirementRef: l.RequirementRef,
			Allocated: l.Allocated, Collected: l.Collected, Delivered: l.Delivered, Returned: l.Returned,
			Lost: l.Lost, InCustody: l.InCustody()}
		if l.Source != nil {
			s := source(*l.Source)
			j.Source = &s
		}
		if l.ValueLimitHundredths != nil {
			v := strconv.FormatInt(*l.ValueLimitHundredths, 10)
			j.ValueLimit = &v
		}
		out.Lines = append(out.Lines, j)
	}
	for _, e := range t.History {
		out.History = append(out.History, eventJSON{At: strconv.FormatInt(int64(e.At), 10), Kind: string(e.Kind),
			TypeID: uint32(e.TypeID), Quantity: e.Quantity, TotalAfter: e.TotalAfter, Channel: string(e.Channel)})
	}
	return out
}

func answer(w http.ResponseWriter, v application.TripView, err error) {
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, trip(v))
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

// idOK: trip, hold and line ids are 32 lowercase hex characters; anything else cannot exist.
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

// ParseM3 reads cubic metres as typed ("1234.5") into micro cubic metres: whole digits and at most
// six decimals; no sign, no exponent, and a result that fits the database's signed 64-bit column.
func ParseM3(raw string) (uint64, bool) {
	whole, frac := raw, ""
	for i := 0; i < len(raw); i++ {
		if raw[i] == '.' {
			whole, frac = raw[:i], raw[i+1:]
			break
		}
	}
	digits := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}
	if whole == "" || len(whole) > 15 || len(frac) > 6 || !digits(whole) || !digits(frac) {
		return 0, false
	}
	n, err := strconv.ParseUint(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	if n > (1<<63-1)/1_000_000 {
		return 0, false
	}
	micro := n * 1_000_000
	scale := uint64(100_000)
	for i := 0; i < len(frac); i++ {
		micro += uint64(frac[i]-'0') * scale
		scale /= 10
	}
	return micro, true
}

// version reads the version query parameter of a DELETE.
func version(r *http.Request) (uint64, bool) {
	v, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
	return v, err == nil
}

// ---- reads

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	list, err := h.svc.List(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	type summary struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Version     uint64 `json:"version"`
		Phase       string `json:"phase"`
		CustodyOpen bool   `json:"custody_open"`
		UpdatedAt   string `json:"updated_at_unix_ms"`
		ToCollect   uint64 `json:"to_collect"`
		InCustody   uint64 `json:"in_custody"`
	}
	out := make([]summary, 0, len(list))
	for _, t := range list {
		out = append(out, summary{ID: t.ID, Name: t.Name, Version: t.Version, Phase: string(t.Phase), CustodyOpen: t.CustodyOpen,
			UpdatedAt: strconv.FormatInt(int64(t.UpdatedAt), 10), ToCollect: t.ToCollect, InCustody: t.InCustody})
	}
	write(w, http.StatusOK, map[string]any{"trips": out})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	v, err := h.svc.Get(r.Context(), a, tid)
	answer(w, v, err)
}

func (h *Handler) suggestions(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	list, err := h.svc.Suggestions(r.Context(), a, tid)
	if err != nil {
		failure(w, err)
		return
	}
	type suggestion struct {
		Source        string  `json:"source"`
		CharacterID   *string `json:"character_id"`
		LocationID    string  `json:"location_id"`
		TypeID        uint32  `json:"type_id"`
		TypeName      *string `json:"type_name"`
		LocationLabel *string `json:"location_label"`
		Available     uint64  `json:"available"`
		Fits          *uint64 `json:"fits"`
	}
	out := make([]suggestion, 0, len(list))
	for _, s := range list {
		g := source(s.Group)
		out = append(out, suggestion{Source: g.Kind, CharacterID: g.CharacterID, LocationID: g.LocationID,
			TypeID: uint32(s.Group.TypeID), TypeName: s.TypeName, LocationLabel: s.LocationLabel,
			Available: s.Available, Fits: s.Fits})
	}
	write(w, http.StatusOK, map[string]any{"suggestions": out})
}

// ---- changes

type createBody struct {
	Name        *string `json:"name"`
	Origin      *string `json:"origin"`
	Destination *string `json:"destination"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var b createBody
	if !decode(w, r, &b) || b.Name == nil || b.Origin == nil || b.Destination == nil {
		badRequest(w)
		return
	}
	v, err := h.svc.Create(r.Context(), a, application.NewTrip{Name: *b.Name, OriginLabel: *b.Origin, DestinationLabel: *b.Destination})
	answer(w, v, err)
}

type editBody struct {
	Version     *uint64  `json:"version"`
	Name        *string  `json:"name"`
	Origin      *string  `json:"origin"`
	Destination *string  `json:"destination"`
	Outbound    noteJSON `json:"outbound"`
	Inbound     noteJSON `json:"inbound"`
}

func (h *Handler) edit(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	var b editBody
	if !decode(w, r, &b) || b.Version == nil || b.Name == nil || b.Origin == nil || b.Destination == nil {
		badRequest(w)
		return
	}
	v, err := h.svc.Edit(r.Context(), a, tid, *b.Version, application.TripEdit{Name: *b.Name, OriginLabel: *b.Origin,
		DestinationLabel: *b.Destination, Outbound: domain.RouteNote(b.Outbound), Inbound: domain.RouteNote(b.Inbound)})
	answer(w, v, err)
}

type holdBody struct {
	Version    *uint64   `json:"version"`
	Name       *string   `json:"name"`
	CapacityM3 *string   `json:"capacity_m3"`
	Accepted   *[]uint32 `json:"accepted"`
}

func (h *Handler) addHold(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	var b holdBody
	if !decode(w, r, &b) || b.Version == nil || b.Name == nil || b.CapacityM3 == nil {
		badRequest(w)
		return
	}
	capacity, ok := ParseM3(*b.CapacityM3)
	if !ok {
		badRequest(w)
		return
	}
	spec := application.HoldSpec{Name: *b.Name, CapacityMicroM3: capacity}
	if b.Accepted != nil {
		spec.Specialised = true
		spec.Accepted = make([]id.Type, 0, len(*b.Accepted))
		for _, t := range *b.Accepted {
			spec.Accepted = append(spec.Accepted, id.Type(t))
		}
	}
	v, err := h.svc.AddHold(r.Context(), a, tid, *b.Version, spec)
	answer(w, v, err)
}

func (h *Handler) removeHold(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid, hold := r.PathValue("id"), r.PathValue("hold")
	if !idOK(tid) || !idOK(hold) {
		notFound(w)
		return
	}
	ver, ok := version(r)
	if !ok {
		badRequest(w)
		return
	}
	v, err := h.svc.RemoveHold(r.Context(), a, tid, ver, hold)
	answer(w, v, err)
}

type exitBody struct {
	Version *uint64 `json:"version"`
	Label   *string `json:"label"`
	Kind    *string `json:"kind"`
}

func (h *Handler) reportExit(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	var b exitBody
	if !decode(w, r, &b) || b.Version == nil || b.Label == nil || b.Kind == nil {
		badRequest(w)
		return
	}
	var kind application.ExitKind
	switch *b.Kind {
	case "gate":
		kind = application.ExitGate
	case "wormhole":
		kind = application.ExitWormhole
	default:
		badRequest(w)
		return
	}
	v, err := h.svc.ReportExit(r.Context(), a, tid, *b.Version, application.ExitReport{Label: *b.Label, Kind: kind})
	answer(w, v, err)
}

type sourceBody struct {
	Kind        *string `json:"kind"`
	CharacterID *string `json:"character_id"`
	LocationID  *string `json:"location_id"`
}

type lineBody struct {
	Version        *uint64     `json:"version"`
	Leg            *string     `json:"leg"`
	HoldID         *string     `json:"hold_id"`
	TypeID         *uint32     `json:"type_id"`
	Quantity       *uint64     `json:"quantity"`
	Source         *sourceBody `json:"source"`
	RequirementRef string      `json:"requirement_ref"`
	ValueLimit     *string     `json:"value_limit_hundredths"`
}

// group reads a stock source of the wire form: a manual source has no character, a character
// source has one.
func (s sourceBody) group(t id.Type) (inventory.GroupKey, bool) {
	if s.Kind == nil || s.LocationID == nil {
		return inventory.GroupKey{}, false
	}
	location, err := strconv.ParseUint(*s.LocationID, 10, 64)
	if err != nil {
		return inventory.GroupKey{}, false
	}
	g := inventory.GroupKey{LocationID: location, TypeID: t}
	switch {
	case *s.Kind == "manual" && s.CharacterID == nil:
		g.Source = inventory.ManualSource()
	case *s.Kind == "character" && s.CharacterID != nil:
		c, err := strconv.ParseUint(*s.CharacterID, 10, 64)
		if err != nil {
			return g, false
		}
		g.Source = inventory.CharacterSource(id.NewCharacter(c))
	default:
		return g, false
	}
	return g, true
}

func (h *Handler) addLine(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	var b lineBody
	if !decode(w, r, &b) || b.Version == nil || b.Leg == nil || b.HoldID == nil || b.TypeID == nil || b.Quantity == nil {
		badRequest(w)
		return
	}
	leg, ok := domain.ParseLeg(*b.Leg)
	if !ok {
		badRequest(w)
		return
	}
	t := id.Type(*b.TypeID)
	line := application.NewLine{Leg: leg, HoldID: *b.HoldID, TypeID: t, Quantity: *b.Quantity, RequirementRef: b.RequirementRef}
	if b.Source != nil {
		g, ok := b.Source.group(t)
		if !ok {
			badRequest(w)
			return
		}
		line.Source = &g
	}
	if b.ValueLimit != nil {
		limit, err := strconv.ParseInt(*b.ValueLimit, 10, 64)
		if err != nil {
			badRequest(w)
			return
		}
		line.ValueLimitHundredths = &limit
	}
	if !idOK(line.HoldID) {
		notFound(w)
		return
	}
	v, err := h.svc.AddLine(r.Context(), a, tid, *b.Version, line)
	answer(w, v, err)
}

func (h *Handler) removeLine(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid, line := r.PathValue("id"), r.PathValue("line")
	if !idOK(tid) || !idOK(line) {
		notFound(w)
		return
	}
	ver, ok := version(r)
	if !ok {
		badRequest(w)
		return
	}
	v, err := h.svc.RemoveLine(r.Context(), a, tid, ver, line)
	answer(w, v, err)
}

type versionBody struct {
	Version *uint64 `json:"version"`
}

// versioned handles the two changes that carry only the version the caller saw.
func (h *Handler) versioned(w http.ResponseWriter, r *http.Request, do func(ctx context.Context, a actor.Actor, trip string, version uint64) (application.TripView, error)) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	tid := r.PathValue("id")
	if !idOK(tid) {
		notFound(w)
		return
	}
	var b versionBody
	if !decode(w, r, &b) || b.Version == nil {
		badRequest(w)
		return
	}
	v, err := do(r.Context(), a, tid, *b.Version)
	answer(w, v, err)
}

func (h *Handler) allocate(w http.ResponseWriter, r *http.Request) { h.versioned(w, r, h.svc.Allocate) }
func (h *Handler) cancel(w http.ResponseWriter, r *http.Request)   { h.versioned(w, r, h.svc.Cancel) }

type stepKind int

const (
	stepCollect stepKind = iota
	stepDeliver
	stepResolve
)

type stepBody struct {
	Expected *uint64 `json:"expected"`
	Target   *uint64 `json:"target"`
	Lost     bool    `json:"lost"`
}

func (h *Handler) step(kind stepKind) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := h.auth.Mutate(w, r)
		if !ok {
			return
		}
		line := r.PathValue("line")
		if !idOK(line) {
			notFound(w)
			return
		}
		var b stepBody
		if !decode(w, r, &b) || b.Expected == nil || b.Target == nil {
			badRequest(w)
			return
		}
		var (
			v   application.TripView
			err error
		)
		switch kind {
		case stepCollect:
			v, err = h.svc.Collect(r.Context(), a, line, *b.Expected, *b.Target, application.Web)
		case stepDeliver:
			v, err = h.svc.Deliver(r.Context(), a, line, *b.Expected, *b.Target, application.Web)
		default:
			v, err = h.svc.Resolve(r.Context(), a, line, *b.Expected, *b.Target, b.Lost, application.Web)
		}
		answer(w, v, err)
	}
}
