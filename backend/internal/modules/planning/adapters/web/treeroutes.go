package web

import (
	"net/http"
	"strconv"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// The build tree routes (ADR 0046). Every route needs the session; every write also needs the
// mutation token. The workspace is the session's: no member of a request names one. A tree id of
// another workspace answers not found, like one that never existed. Ids of places and hubs and all
// quantities and money travel as decimal text; type ids, versions and counts of units are numbers.

func (h *Handler) treeMounts() []httpserver.Mount {
	const base = "/api/v1/planning/trees"
	return []httpserver.Mount{
		{Pattern: "POST " + base + "/preview", Handler: http.HandlerFunc(h.treePreview)},
		{Pattern: "POST " + base, Handler: http.HandlerFunc(h.treeCreate)},
		{Pattern: "GET " + base, Handler: http.HandlerFunc(h.treeList)},
		{Pattern: "GET " + base + "/{tree}", Handler: http.HandlerFunc(h.treeGet)},
		{Pattern: "PUT " + base + "/{tree}/nodes/{node}/mode", Handler: http.HandlerFunc(h.treeFlip)},
		{Pattern: "PUT " + base + "/{tree}/nodes/{node}/pick", Handler: http.HandlerFunc(h.treeSetPick)},
		{Pattern: "DELETE " + base + "/{tree}/nodes/{node}/pick", Handler: http.HandlerFunc(h.treeClearPick)},
		{Pattern: "POST " + base + "/{tree}/nodes/{node}/accept", Handler: http.HandlerFunc(h.treeAccept)},
		{Pattern: "POST " + base + "/{tree}/cancel", Handler: http.HandlerFunc(h.treeCancel)},
		{Pattern: "GET /api/v1/planning/open-trips", Handler: http.HandlerFunc(h.openTrips)},
		{Pattern: "GET /api/v1/planning/settings", Handler: http.HandlerFunc(h.settingsGet)},
		{Pattern: "PUT /api/v1/planning/settings", Handler: http.HandlerFunc(h.settingsPut)},
	}
}

func badRequest(w http.ResponseWriter) { fail(w, http.StatusBadRequest, "bad_request") }

// text is a decimal id of a place or hub: digits only, no sign, no leading zero, at most 19 digits.
func text(n uint64) string { return strconv.FormatUint(n, 10) }

func parseText(raw string) (uint64, bool) {
	if raw == "" || len(raw) > 19 || (len(raw) > 1 && raw[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	return n, err == nil
}

// ---- wire forms

type figureJSON struct {
	State    string   `json:"state"`
	Total    *string  `json:"total"`
	Priced   *string  `json:"priced"`
	Unpriced string   `json:"unpriced"`
	Fresh    bool     `json:"fresh"`
	Reasons  []string `json:"reasons"`
}

func hundredths(p money.Price) *string {
	s := strconv.FormatInt(p.Hundredths(), 10)
	return &s
}

// figure is the wire form of a cost. Only a complete figure has a total; a partial one has the
// priced part and says how many units are unpriced; an unknown one has neither. A figure that was
// never set reads as unknown.
func figure(f domain.Figure) figureJSON {
	out := figureJSON{State: "unknown", Unpriced: "0", Reasons: []string{}}
	switch f.State() {
	case domain.Complete:
		out.State = "complete"
		if t, ok := f.Total(); ok {
			out.Total, out.Priced = hundredths(t), hundredths(t)
		}
	case domain.Partial:
		out.State = "partial"
		if p, ok := f.Priced(); ok {
			out.Priced = hundredths(p)
		}
		out.Unpriced = text(f.Unpriced())
	}
	out.Fresh = f.Fresh()
	for _, r := range f.Reasons() {
		out.Reasons = append(out.Reasons, string(r))
	}
	return out
}

type offerJSON struct {
	HubID          string     `json:"hub_id"`
	Buy            figureJSON `json:"buy"`
	UnitsOffered   string     `json:"units_offered"`
	HaulingCounted bool       `json:"hauling_counted"`
	ObservedAt     *string    `json:"observed_at_unix_ms"`
	Freshness      string     `json:"freshness"`
	AgeSeconds     *uint64    `json:"age_seconds"`
}

type blockJSON struct {
	Side  string  `json:"side"`
	HubID *string `json:"hub_id"`
	Why   string  `json:"why"`
}

type verdictJSON struct {
	Mark   *string     `json:"mark"`
	HubID  *string     `json:"hub_id"`
	Blocks []blockJSON `json:"blocks"`
}

type inputJSON struct {
	TypeID uint32 `json:"type_id"`
	Need   string `json:"need"`
}

type positionJSON struct {
	Received        string `json:"received"`
	NeededNow       string `json:"needed_now"`
	ExpectedLocally string `json:"expected_locally"`
	StillToBuy      string `json:"still_to_buy"`
	ToBuild         string `json:"to_build"`
}

type pickJSON struct {
	Source     string `json:"source"`
	LocationID string `json:"location_id"`
	Free       string `json:"free"`
	Units      string `json:"units"`
	Counts     bool   `json:"counts"`
	Override   bool   `json:"override"`
}

type nodeJSON struct {
	TypeID    uint32        `json:"type_id"`
	Depth     int           `json:"depth"`
	Quantity  string        `json:"quantity"`
	Mode      string        `json:"mode"`
	Buildable bool          `json:"buildable"`
	Reason    *string       `json:"reason"`
	Runs      string        `json:"runs"`
	Surplus   string        `json:"surplus"`
	Inputs    []inputJSON   `json:"inputs"`
	GoalID    *string       `json:"goal_id"`
	Position  *positionJSON `json:"position"`
	Stock     struct {
		Picks []pickJSON `json:"picks"`
	} `json:"stock"`
	CommittedNotOnTrip bool        `json:"committed_not_on_trip"`
	Build              figureJSON  `json:"build"`
	Offers             []offerJSON `json:"offers"`
	Verdict            verdictJSON `json:"verdict"`
	Seconds            *string     `json:"seconds"`
}

type treeJSON struct {
	ID         *string    `json:"id"`
	Version    *uint64    `json:"version"`
	RootTypeID uint32     `json:"root_type_id"`
	Units      string     `json:"units"`
	Source     string     `json:"source"`
	LocationID string     `json:"location_id"`
	Nodes      []nodeJSON `json:"nodes"`
}

func optText(n uint64) *string {
	if n == 0 {
		return nil
	}
	s := text(n)
	return &s
}

func offer(o domain.HubOffer) offerJSON {
	out := offerJSON{HubID: text(o.Hub), Buy: figure(o.Buy), UnitsOffered: num(o.UnitsOffered), HaulingCounted: o.HaulingCounted,
		ObservedAt: optMs(o.ObservedAt), Freshness: o.Freshness.Kind.String()}
	if o.Freshness.Kind == market.Stale {
		age := uint64(o.Freshness.Age / time.Second)
		out.AgeSeconds = &age
	}
	return out
}

func node(n application.NodeView) nodeJSON {
	out := nodeJSON{TypeID: uint32(n.Type), Depth: n.Depth, Quantity: num(n.Quantity), Mode: string(n.Mode), Buildable: n.Buildable,
		Runs: num(n.Runs), Surplus: num(n.Surplus), Inputs: []inputJSON{}, CommittedNotOnTrip: n.CommittedNotOnTrip, Build: figure(n.Build),
		Offers: []offerJSON{}}
	out.Stock.Picks = []pickJSON{}
	if n.Reason != "" {
		r := string(n.Reason)
		out.Reason = &r
	}
	if n.GoalID != "" {
		g := n.GoalID
		out.GoalID = &g
	}
	if n.Seconds != nil {
		s := num(*n.Seconds)
		out.Seconds = &s
	}
	for _, in := range n.Inputs {
		out.Inputs = append(out.Inputs, inputJSON{TypeID: uint32(in.Type), Need: num(in.Need)})
	}
	if p := n.Position; p != nil {
		out.Position = &positionJSON{Received: num(p.Received), NeededNow: num(p.NeededNow), ExpectedLocally: num(p.ExpectedLocally),
			StillToBuy: num(p.StillToBuy), ToBuild: num(p.ToBuild)}
	}
	for _, p := range n.Stock.Picks {
		out.Stock.Picks = append(out.Stock.Picks, pickJSON{Source: p.Key.Source.String(), LocationID: text(p.Key.LocationID), Free: num(p.Free),
			Units: num(p.Units), Counts: p.Counts, Override: p.Override})
	}
	for _, o := range n.Offers {
		out.Offers = append(out.Offers, offer(o))
	}
	out.Verdict.Blocks = []blockJSON{}
	if n.Verdict.Mark != domain.MarkNone {
		m := string(n.Verdict.Mark)
		out.Verdict.Mark = &m
	}
	out.Verdict.HubID = optText(n.Verdict.Hub)
	for _, b := range n.Verdict.Blocks {
		out.Verdict.Blocks = append(out.Verdict.Blocks, blockJSON{Side: string(b.Side), HubID: optText(b.Hub), Why: string(b.Why)})
	}
	return out
}

func tree(v application.TreeView) treeJSON {
	out := treeJSON{RootTypeID: uint32(v.Root), Units: num(v.Units), Source: v.Source.String(), LocationID: text(v.LocationID), Nodes: []nodeJSON{}}
	if v.ID != "" {
		id := v.ID
		out.ID = &id
		ver := v.Version
		out.Version = &ver
	}
	for _, n := range v.Nodes {
		out.Nodes = append(out.Nodes, node(n))
	}
	return out
}

// ---- requests

type specBody struct {
	Root       *uint32  `json:"root_type_id"`
	Units      *uint64  `json:"units"`
	Source     *string  `json:"source"`
	LocationID *string  `json:"location_id"`
	BuildAll   bool     `json:"build_all"`
	Build      []uint32 `json:"build"`
}

// readSpec reads a tree to preview or create. Every member but the two lists is required.
func readSpec(w http.ResponseWriter, r *http.Request) (application.TreeSpec, bool) {
	var b specBody
	if !decode(w, r, &b) || b.Root == nil || b.Units == nil || b.Source == nil || b.LocationID == nil {
		badRequest(w)
		return application.TreeSpec{}, false
	}
	src, err := inventory.ParseSource(*b.Source)
	loc, ok := parseText(*b.LocationID)
	if err != nil || !ok {
		badRequest(w)
		return application.TreeSpec{}, false
	}
	spec := application.TreeSpec{Root: id.Type(*b.Root), Units: *b.Units, Source: src, LocationID: loc, BuildAll: b.BuildAll}
	for _, t := range b.Build {
		spec.Build = append(spec.Build, id.Type(t))
	}
	return spec, true
}

// treeID is the tree in the path, or false after answering not found.
func treeID(w http.ResponseWriter, r *http.Request) (string, bool) {
	t := r.PathValue("tree")
	if !idOK(t) {
		fail(w, http.StatusNotFound, "not_found")
		return "", false
	}
	return t, true
}

// nodeID is the node type in the path, or false after answering bad request.
func nodeID(w http.ResponseWriter, r *http.Request) (id.Type, bool) {
	n, err := strconv.ParseUint(r.PathValue("node"), 10, 32)
	if err != nil {
		badRequest(w)
		return 0, false
	}
	return id.Type(n), true
}

type versionBody struct {
	Version *uint64 `json:"version"`
}

// ---- handlers

func (h *Handler) treePreview(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	spec, ok := readSpec(w, r)
	if !ok {
		return
	}
	v, err := h.trees.Preview(r.Context(), a, spec)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

func (h *Handler) treeCreate(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	spec, ok := readSpec(w, r)
	if !ok {
		return
	}
	v, err := h.trees.Create(r.Context(), a, spec)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusCreated, tree(v))
}

type summaryJSON struct {
	ID         string `json:"id"`
	RootTypeID uint32 `json:"root_type_id"`
	Units      string `json:"units"`
	Source     string `json:"source"`
	LocationID string `json:"location_id"`
	State      string `json:"state"`
	Version    uint64 `json:"version"`
	Goals      int    `json:"goals"`
	CreatedAt  string `json:"created_at_unix_ms"`
	UpdatedAt  string `json:"updated_at_unix_ms"`
}

// treeList shows the headers of the workspace's trees, newest first. It carries no price or stock:
// the pilot opens a tree to read those.
func (h *Handler) treeList(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	list, err := h.trees.List(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	out := struct {
		Trees []summaryJSON `json:"trees"`
	}{Trees: []summaryJSON{}}
	for _, t := range list {
		out.Trees = append(out.Trees, summaryJSON{ID: t.ID, RootTypeID: uint32(t.Root), Units: num(t.Units), Source: t.Source.String(),
			LocationID: text(t.LocationID), State: string(t.State), Version: t.Version, Goals: t.Goals,
			CreatedAt: strconv.FormatInt(int64(t.CreatedAt), 10), UpdatedAt: strconv.FormatInt(int64(t.UpdatedAt), 10)})
	}
	write(w, http.StatusOK, out)
}

func (h *Handler) treeGet(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	v, err := h.trees.Get(r.Context(), a, t)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

func (h *Handler) treeFlip(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	n, ok := nodeID(w, r)
	if !ok {
		return
	}
	var b struct {
		Version *uint64 `json:"version"`
		Mode    string  `json:"mode"`
	}
	if !decode(w, r, &b) || b.Version == nil || (b.Mode != string(domain.ModeBuild) && b.Mode != string(domain.ModeBuy)) {
		badRequest(w)
		return
	}
	v, err := h.trees.Flip(r.Context(), a, t, *b.Version, n, domain.Mode(b.Mode))
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

func (h *Handler) treeSetPick(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	n, ok := nodeID(w, r)
	if !ok {
		return
	}
	var b struct {
		Version    *uint64 `json:"version"`
		Source     *string `json:"source"`
		LocationID *string `json:"location_id"`
	}
	if !decode(w, r, &b) || b.Version == nil || b.Source == nil || b.LocationID == nil {
		badRequest(w)
		return
	}
	src, err := inventory.ParseSource(*b.Source)
	loc, ok := parseText(*b.LocationID)
	if err != nil || !ok {
		badRequest(w)
		return
	}
	v, err := h.trees.SetPick(r.Context(), a, t, *b.Version, n, inventory.GroupKey{Source: src, LocationID: loc, TypeID: n})
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

// treeClearPick takes the tree version from the query: a DELETE carries no body.
func (h *Handler) treeClearPick(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	n, ok := nodeID(w, r)
	if !ok {
		return
	}
	version, err := strconv.ParseUint(r.URL.Query().Get("version"), 10, 64)
	if err != nil {
		badRequest(w)
		return
	}
	v, err := h.trees.ClearPick(r.Context(), a, t, version, n)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

func (h *Handler) treeAccept(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	n, ok := nodeID(w, r)
	if !ok {
		return
	}
	var b struct {
		Trip        string  `json:"trip"`
		TripVersion *uint64 `json:"trip_version"`
		Hold        string  `json:"hold"`
	}
	if !decode(w, r, &b) || b.Trip == "" || b.TripVersion == nil {
		badRequest(w)
		return
	}
	v, err := h.trees.AcceptBuy(r.Context(), a, t, n, b.Trip, *b.TripVersion, b.Hold)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

func (h *Handler) treeCancel(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	t, ok := treeID(w, r)
	if !ok {
		return
	}
	var b versionBody
	if !decode(w, r, &b) || b.Version == nil {
		badRequest(w)
		return
	}
	v, err := h.trees.Cancel(r.Context(), a, t, *b.Version)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, tree(v))
}

type holdJSON struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	CapacityM3  string   `json:"capacity_micro_m3"`
	Specialised bool     `json:"specialised"`
	Accepted    []uint32 `json:"accepted"`
}

type tripJSON struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Version     uint64     `json:"version"`
	Origin      string     `json:"origin"`
	Destination string     `json:"destination"`
	UpdatedAt   string     `json:"updated_at_unix_ms"`
	Holds       []holdJSON `json:"holds"`
}

func (h *Handler) openTrips(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	open, err := h.trees.OpenTrips(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	out := struct {
		Trips []tripJSON `json:"trips"`
	}{Trips: []tripJSON{}}
	for _, t := range open {
		tj := tripJSON{ID: t.ID, Name: t.Name, Version: t.Version, Origin: t.OriginLabel, Destination: t.DestinationLabel,
			UpdatedAt: strconv.FormatInt(int64(t.UpdatedAt), 10), Holds: []holdJSON{}}
		for _, hd := range t.Holds {
			hj := holdJSON{ID: hd.ID, Name: hd.Name, CapacityM3: num(hd.CapacityMicroM3), Specialised: hd.Specialised, Accepted: []uint32{}}
			for _, ty := range hd.Accepted {
				hj.Accepted = append(hj.Accepted, uint32(ty))
			}
			tj.Holds = append(tj.Holds, hj)
		}
		out.Trips = append(out.Trips, tj)
	}
	write(w, http.StatusOK, out)
}

type settingsJSON struct {
	Hubs             []string `json:"hubs"`
	ValuationHub     *string  `json:"valuation_hub"`
	HaulingRate      *string  `json:"hauling_rate"`
	FacilityProfile  *string  `json:"facility_profile"`
	FacilityProfiles []string `json:"facility_profiles"`
}

func settingsOut(s application.HubSettings, profiles []string) settingsJSON {
	out := settingsJSON{Hubs: []string{}, ValuationHub: optText(s.ValuationHub), FacilityProfiles: []string{}}
	for _, hub := range s.Hubs {
		out.Hubs = append(out.Hubs, text(hub))
	}
	if s.HaulingRate != nil {
		r := strconv.FormatInt(*s.HaulingRate, 10)
		out.HaulingRate = &r
	}
	if s.FacilityProfile != "" {
		p := s.FacilityProfile
		out.FacilityProfile = &p
	}
	out.FacilityProfiles = append(out.FacilityProfiles, profiles...)
	return out
}

func (h *Handler) settingsGet(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	s, err := h.trees.Settings(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	profiles, err := h.trees.FacilityProfiles(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, settingsOut(s, profiles))
}

type settingsBody struct {
	Hubs            *[]string `json:"hubs"`
	ValuationHub    *string   `json:"valuation_hub"`
	HaulingRate     *string   `json:"hauling_rate"`
	FacilityProfile *string   `json:"facility_profile"`
}

func (h *Handler) settingsPut(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var b settingsBody
	if !decode(w, r, &b) || b.Hubs == nil || b.ValuationHub == nil || len(*b.Hubs) > application.MaxHubs {
		badRequest(w)
		return
	}
	var s application.HubSettings
	valuation, vok := parseText(*b.ValuationHub)
	if !vok {
		badRequest(w)
		return
	}
	s.ValuationHub = valuation
	for _, raw := range *b.Hubs {
		hub, ok := parseText(raw)
		if !ok {
			badRequest(w)
			return
		}
		s.Hubs = append(s.Hubs, hub)
	}
	if b.HaulingRate != nil {
		rate, ok := parseText(*b.HaulingRate)
		if !ok || rate > 1<<62 {
			badRequest(w)
			return
		}
		r := int64(rate)
		s.HaulingRate = &r
	}
	if b.FacilityProfile != nil {
		s.FacilityProfile = *b.FacilityProfile
	}
	saved, err := h.trees.SetSettings(r.Context(), a, s)
	if err != nil {
		failure(w, err)
		return
	}
	profiles, err := h.trees.FacilityProfiles(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, settingsOut(saved, profiles))
}
