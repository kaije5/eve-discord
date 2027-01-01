// Package web is the browser adapter of planning: GET /api/v1/planning and the replan action of a
// missed line. The workspace comes from the authenticated session and from nothing in the request.
// Quantities that can exceed a browser number travel as text; an unknown value is null, never zero.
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
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const maxBody = 4 << 10

// Console is what the routes need from the planning use cases.
type Console interface {
	Overview(ctx context.Context, a actor.Actor) (application.Overview, error)
	Replan(ctx context.Context, a actor.Actor, goal string, version uint64, line uint32, p domain.Policy) (application.GoalView, error)
}

// TreeConsole is what the build tree routes need from the planning use cases.
type TreeConsole interface {
	List(ctx context.Context, a actor.Actor) ([]application.TreeSummary, error)
	Preview(ctx context.Context, a actor.Actor, spec application.TreeSpec) (application.TreeView, error)
	Create(ctx context.Context, a actor.Actor, spec application.TreeSpec) (application.TreeView, error)
	Get(ctx context.Context, a actor.Actor, tree string) (application.TreeView, error)
	Flip(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type, mode domain.Mode) (application.TreeView, error)
	SetPick(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type, key inventory.GroupKey) (application.TreeView, error)
	ClearPick(ctx context.Context, a actor.Actor, tree string, version uint64, node id.Type) (application.TreeView, error)
	AcceptBuy(ctx context.Context, a actor.Actor, tree string, node id.Type, trip string, tripVersion uint64, hold string) (application.TreeView, error)
	Cancel(ctx context.Context, a actor.Actor, tree string, version uint64) (application.TreeView, error)
	OpenTrips(ctx context.Context, a actor.Actor) ([]trips.OpenTrip, error)
	Settings(ctx context.Context, a actor.Actor) (application.HubSettings, error)
	SetSettings(ctx context.Context, a actor.Actor, s application.HubSettings) (application.HubSettings, error)
	FacilityProfiles(ctx context.Context, a actor.Actor) ([]string, error)
}

// Handler serves the planning routes.
type Handler struct {
	auth   webauth.Authenticator
	svc    Console
	trees  TreeConsole
	profit ProfitConsole
	lookup Names
}

// New builds the handler. With no tree console only the goal routes are mounted.
func New(auth webauth.Authenticator, svc Console, trees TreeConsole) *Handler {
	return &Handler{auth: auth, svc: svc, trees: trees}
}

// Mounts are the routes to register.
func (h *Handler) Mounts() []httpserver.Mount {
	mounts := []httpserver.Mount{
		{Pattern: "GET /api/v1/planning", Handler: http.HandlerFunc(h.overview)},
		{Pattern: "POST /api/v1/planning/goals/{goal}/lines/{line}/replan", Handler: http.HandlerFunc(h.replan)},
	}
	if h.trees != nil {
		mounts = append(mounts, h.treeMounts()...)
	}
	if h.profit != nil {
		mounts = append(mounts, h.profitMounts()...)
	}
	if h.lookup != nil {
		mounts = append(mounts, h.nameMounts()...)
	}
	return mounts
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
	var (
		invalid  application.Invalid
		exceeded *application.Exceeds
		te       *domain.TreeError
	)
	switch {
	case errors.Is(err, application.ErrNotFound):
		fail(w, http.StatusNotFound, "not_found")
	case errors.Is(err, application.ErrConflict):
		fail(w, http.StatusConflict, "conflict")
	case errors.Is(err, application.ErrProfitLimit):
		fail(w, http.StatusConflict, "profit_limit")
	case errors.As(err, &exceeded):
		fail(w, http.StatusConflict, "exceeds")
	case errors.Is(err, application.ErrSuggestionsOff):
		fail(w, http.StatusConflict, "suggestions_off")
	case errors.Is(err, application.ErrPlanStarted):
		fail(w, http.StatusConflict, "plan_started")
	case errors.Is(err, trips.ErrPaused):
		fail(w, http.StatusConflict, "dispatch_paused")
	case errors.As(err, &te) && errors.Is(err, domain.ErrTreeLimit):
		write(w, http.StatusBadRequest, map[string]string{"error": "tree_limit", "limit": string(te.Limit)})
	case errors.Is(err, domain.ErrTreeCycle):
		fail(w, http.StatusBadRequest, "tree_cycle")
	case errors.Is(err, domain.ErrTooLarge):
		fail(w, http.StatusBadRequest, "too_large")
	case errors.Is(err, domain.ErrInvalidTree):
		fail(w, http.StatusBadRequest, "invalid_tree")
	case errors.As(err, &invalid):
		write(w, http.StatusBadRequest, map[string]string{"error": "rejected", "message": string(invalid)})
	default:
		if !errors.Is(err, application.ErrUnavailable) {
			slog.Warn("planning route failed")
		}
		fail(w, http.StatusServiceUnavailable, "unavailable")
	}
}

type lineJSON struct {
	LineNo          uint32 `json:"line_no"`
	Revision        uint32 `json:"revision"`
	TypeID          uint32 `json:"type_id"`
	Quantity        string `json:"quantity"`
	Policy          string `json:"policy"`
	Received        string `json:"received"`
	NeededNow       string `json:"needed_now"`
	ExpectedLocally string `json:"expected_locally"`
	StillToBuy      string `json:"still_to_buy"`
	ToBuild         string `json:"to_build"`
	Blocked         bool   `json:"blocked"`
}

type suggestionJSON struct {
	ID       string  `json:"id"`
	LineNo   uint32  `json:"line_no"`
	TypeID   uint32  `json:"type_id"`
	Kind     string  `json:"kind"`
	Quantity string  `json:"quantity"`
	Status   string  `json:"status"`
	DueAt    *string `json:"due_at_unix_ms"`
	Received string  `json:"received"`
}

type exceptionJSON struct {
	LineNo uint32 `json:"line_no"`
	Kind   string `json:"kind"`
}

type goalJSON struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	ProductTypeID     uint32           `json:"product_type_id"`
	Units             string           `json:"units"`
	State             string           `json:"state"`
	Version           uint64           `json:"version"`
	PlanID            *string          `json:"plan_id"`
	InputsConsumed    bool             `json:"inputs_consumed"`
	DeliveredOutput   *string          `json:"delivered_output"`
	SurplusExportable string           `json:"surplus_exportable"`
	Exported          string           `json:"exported"`
	Lines             []lineJSON       `json:"lines"`
	Suggestions       []suggestionJSON `json:"suggestions"`
	Exceptions        []exceptionJSON  `json:"exceptions"`
}

type overviewJSON struct {
	SuggestionsEnabled bool       `json:"suggestions_enabled"`
	Goals              []goalJSON `json:"goals"`
}

func num(n uint64) string { return strconv.FormatUint(n, 10) }

func optMs(t *clock.Millis) *string {
	if t == nil {
		return nil
	}
	s := strconv.FormatInt(int64(*t), 10)
	return &s
}

// goal is the wire form of a goal. Lists are never null.
func goal(g application.GoalView) goalJSON {
	out := goalJSON{ID: g.ID, Name: g.Name, ProductTypeID: uint32(g.ProductTypeID), Units: num(g.Units), State: string(g.State),
		Version: g.Version, PlanID: g.PlanID, InputsConsumed: g.InputsConsumed, SurplusExportable: num(g.SurplusExportable),
		Exported: num(g.Exported), Lines: []lineJSON{}, Suggestions: []suggestionJSON{}, Exceptions: []exceptionJSON{}}
	if g.DeliveredOutput != nil {
		s := num(*g.DeliveredOutput)
		out.DeliveredOutput = &s
	}
	for _, l := range g.Lines {
		out.Lines = append(out.Lines, lineJSON{LineNo: l.LineNo, Revision: l.Revision, TypeID: uint32(l.TypeID), Quantity: num(l.Quantity),
			Policy: string(l.Policy), Received: num(l.Received), NeededNow: num(l.NeededNow), ExpectedLocally: num(l.ExpectedLocally),
			StillToBuy: num(l.StillToBuy), ToBuild: num(l.ToBuild), Blocked: l.Blocked})
	}
	for _, s := range g.Suggestions {
		out.Suggestions = append(out.Suggestions, suggestionJSON{ID: s.ID, LineNo: s.LineNo, TypeID: uint32(s.TypeID), Kind: string(s.Kind),
			Quantity: num(s.Quantity), Status: string(s.Status), DueAt: optMs(s.DueAt), Received: num(s.Received)})
	}
	for _, e := range g.Exceptions {
		out.Exceptions = append(out.Exceptions, exceptionJSON{LineNo: e.LineNo, Kind: string(e.Kind)})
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
	out := overviewJSON{SuggestionsEnabled: o.SuggestionsEnabled, Goals: []goalJSON{}}
	for _, g := range o.Goals {
		out.Goals = append(out.Goals, goal(g))
	}
	write(w, http.StatusOK, out)
}

type replanBody struct {
	Version *uint64 `json:"version"`
	Policy  string  `json:"policy"`
}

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

// idOK: goal ids are 32 lowercase hex characters; anything else cannot exist.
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

func (h *Handler) replan(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	goalID := r.PathValue("goal")
	if !idOK(goalID) {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	line, err := strconv.ParseUint(r.PathValue("line"), 10, 32)
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	var body replanBody
	if !decode(w, r, &body) || body.Version == nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	policy, ok := domain.ParsePolicy(body.Policy)
	if !ok {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	g, err := h.svc.Replan(r.Context(), a, goalID, *body.Version, uint32(line), policy)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, goal(g))
}
