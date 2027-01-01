package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// The profit finder routes (L04, ADR 0047). Every route needs the session; every write also needs
// the origin and the mutation token. The workspace is the session's: no member of a request names
// one, and a product that is not one of this workspace's rows answers not found. ISK is integer
// hundredths and travels as text, with a sign where a result can be a loss. An unknown figure is
// null or a figure with state "unknown", never 0. Every row carries `formula` and `label` (the
// label is "formula not yet checked in game" until the owner's comparison is recorded), so no
// client can drop it.
//
// The dismiss and restore routes are /profit/dismissed and /profit/dismissed/{product}, not
// /profit/{product}/dismiss as the design first sketched: the method and path
// DELETE /profit/{product}/dismiss would be ambiguous with DELETE /profit/watch/{product} (both
// match /profit/watch/dismiss), which the router refuses.

// ProfitConsole is what the finder routes need from the planning use cases.
type ProfitConsole interface {
	List(ctx context.Context, a actor.Actor, v application.ProfitView) (application.ProfitList, error)
	Row(ctx context.Context, a actor.Actor, product id.Type) (application.ProfitRow, error)
	Settings(ctx context.Context, a actor.Actor) (application.ProfitSettings, error)
	FacilityProfileNames(ctx context.Context, a actor.Actor) ([]string, error)
	SaveSettings(ctx context.Context, a actor.Actor, s application.ProfitSettings, version uint64) (uint64, error)
	Lists(ctx context.Context, a actor.Actor) (application.ProfitLists, error)
	Watch(ctx context.Context, a actor.Actor, item application.ProfitWatchItem) error
	Unwatch(ctx context.Context, a actor.Actor, product id.Type) error
	Hide(ctx context.Context, a actor.Actor, blueprint id.Type) error
	Unhide(ctx context.Context, a actor.Actor, blueprint id.Type) error
	Dismiss(ctx context.Context, a actor.Actor, product id.Type) error
	Restore(ctx context.Context, a actor.Actor, product id.Type) error
	MarkSeen(ctx context.Context, a actor.Actor, product id.Type) (bool, error)
}

// WithProfit mounts the profit finder routes too.
func (h *Handler) WithProfit(c ProfitConsole) *Handler { h.profit = c; return h }

func (h *Handler) profitMounts() []httpserver.Mount {
	const base = "/api/v1/planning/profit"
	return []httpserver.Mount{
		{Pattern: "GET " + base, Handler: http.HandlerFunc(h.profitList)},
		{Pattern: "GET " + base + "/settings", Handler: http.HandlerFunc(h.profitSettingsGet)},
		{Pattern: "PUT " + base + "/settings", Handler: http.HandlerFunc(h.profitSettingsPut)},
		{Pattern: "POST " + base + "/watch", Handler: http.HandlerFunc(h.profitWatch)},
		{Pattern: "DELETE " + base + "/watch/{product}", Handler: http.HandlerFunc(h.profitUnwatch)},
		{Pattern: "POST " + base + "/hidden", Handler: http.HandlerFunc(h.profitHide)},
		{Pattern: "DELETE " + base + "/hidden/{blueprint}", Handler: http.HandlerFunc(h.profitUnhide)},
		{Pattern: "POST " + base + "/dismissed", Handler: http.HandlerFunc(h.profitDismiss)},
		{Pattern: "DELETE " + base + "/dismissed/{product}", Handler: http.HandlerFunc(h.profitRestore)},
		{Pattern: "GET " + base + "/{product}", Handler: http.HandlerFunc(h.profitRow)},
		{Pattern: "POST " + base + "/{product}/seen", Handler: http.HandlerFunc(h.profitSeen)},
	}
}

// ---- wire forms

// amountText is a signed amount in hundredths as text; amountPtr is null for an unknown one.
func amountText(a money.Amount) string { return strconv.FormatInt(a.Hundredths(), 10) }

func amountPtr(a money.Amount, ok bool) *string {
	if !ok {
		return nil
	}
	s := amountText(a)
	return &s
}

func optAmount(o money.Opt[money.Amount]) *string {
	a, ok := o.Get()
	return amountPtr(a, ok)
}

type signedJSON struct {
	State   string   `json:"state"`
	Amount  *string  `json:"amount"`
	Priced  *string  `json:"priced"`
	Fresh   bool     `json:"fresh"`
	Reasons []string `json:"reasons"`
}

// signed is the wire form of a result that may be a loss. Only a complete result has an amount; a
// partial one has what was priced; an unknown one has neither. One that was never set is unknown.
func signed(s domain.Signed) signedJSON {
	out := signedJSON{State: "unknown", Fresh: s.Fresh(), Reasons: []string{}}
	switch s.State() {
	case domain.Complete:
		out.State = "complete"
	case domain.Partial:
		out.State = "partial"
	}
	a, ok := s.Amount()
	out.Amount = amountPtr(a, ok)
	p, ok := s.Priced()
	out.Priced = amountPtr(p, ok)
	for _, r := range s.Reasons() {
		out.Reasons = append(out.Reasons, string(r))
	}
	return out
}

type metricJSON struct {
	Value  *string `json:"value"`
	Reason *string `json:"reason"`
}

func metric(m domain.Metric) metricJSON {
	if v, ok := m.Value(); ok {
		s := strconv.FormatInt(v, 10)
		return metricJSON{Value: &s}
	}
	if r := string(m.Reason()); r != "" {
		return metricJSON{Reason: &r}
	}
	return metricJSON{}
}

type saleJSON struct {
	Basis          string     `json:"basis"`
	Gross          figureJSON `json:"gross"`
	Fees           figureJSON `json:"fees"`
	Hauling        figureJSON `json:"hauling"`
	HaulingCounted bool       `json:"hauling_counted"`
	Net            signedJSON `json:"net"`
	BeforeFees     signedJSON `json:"before_fees"`
}

func sale(s domain.Sale) saleJSON {
	return saleJSON{Basis: string(s.Basis), Gross: figure(s.Gross), Fees: figure(s.Fees), Hauling: figure(s.Hauling),
		HaulingCounted: s.HaulingCounted, Net: signed(s.Net), BeforeFees: signed(s.BeforeFees)}
}

type figuresJSON struct {
	ProfitPerHour metricJSON `json:"profit_per_hour"`
	MarginBP      metricJSON `json:"margin_bp"`
	ProfitPerM3   metricJSON `json:"profit_per_m3"`
}

// profitRowJSON is a row of the list. A row of the list has no material lines, hub table or
// history: those are the detail of one row.
type profitRowJSON struct {
	ProductID       uint32      `json:"product_id"`
	Group           string      `json:"group"`
	Reasons         []string    `json:"reasons"`
	Quality         string      `json:"quality"`
	Outlier         bool        `json:"outlier"`
	Formula         string      `json:"formula"`
	Label           string      `json:"label"`
	Watched         bool        `json:"watched"`
	Owned           bool        `json:"owned"`
	CanBuild        bool        `json:"can_build"`
	BlueprintID     *uint32     `json:"blueprint_id"`
	CharacterID     *string     `json:"character_id"`
	BorrowedFrom    *string     `json:"borrowed_from_character_id"`
	BlueprintStale  bool        `json:"blueprint_stale"`
	ME              uint8       `json:"me"`
	TE              uint8       `json:"te"`
	Runs            string      `json:"runs"`
	Units           string      `json:"units"`
	Absorbed        string      `json:"absorbed"`
	HubID           *string     `json:"hub_id"`
	Materials       figureJSON  `json:"materials"`
	Install         figureJSON  `json:"install"`
	Invested        figureJSON  `json:"invested"`
	PartsWithRecipe int         `json:"parts_with_recipe"`
	Seconds         *string     `json:"seconds"`
	Sale            saleJSON    `json:"sale"`
	OtherSale       saleJSON    `json:"other_sale"`
	Profit          signedJSON  `json:"profit"`
	OtherProfit     signedJSON  `json:"other_profit"`
	BeforeFees      signedJSON  `json:"before_fees"`
	Figures         figuresJSON `json:"figures"`
	ObservedAt      *string     `json:"observed_at_unix_ms"`
	RankValue       *string     `json:"rank_value"`
	Limit           *string     `json:"limit"`
}

func profitRow(r application.ProfitRow) profitRowJSON {
	out := profitRowJSON{ProductID: uint32(r.Product), Group: string(r.Group), Reasons: []string{}, Quality: string(r.Quality), Outlier: r.Outlier,
		Formula: formulaName(r.Formula), Label: r.Label, Watched: r.Watched, Owned: r.Owned, CanBuild: r.CanBuild, BlueprintStale: r.BlueprintStale,
		ME: r.ME, TE: r.TE, Runs: num(r.Runs), Units: num(r.Units), Absorbed: num(r.Absorbed), HubID: optText(r.Hub),
		Materials: figure(r.Materials), Install: figure(r.Install), Invested: figure(r.Invested), PartsWithRecipe: r.PartsWithRecipe,
		Sale: sale(r.Sale), OtherSale: sale(r.Other), Profit: signed(r.Profit), OtherProfit: signed(r.OtherProfit), BeforeFees: signed(r.BeforeFees),
		Figures: figuresJSON{ProfitPerHour: metric(r.Figures.PerHour), MarginBP: metric(r.Figures.MarginBP), ProfitPerM3: metric(r.Figures.PerM3)}}
	for _, why := range r.Reasons {
		out.Reasons = append(out.Reasons, string(why))
	}
	if r.Blueprint != 0 {
		b := uint32(r.Blueprint)
		out.BlueprintID = &b
	}
	if c := r.Character.Get(); c != 0 {
		s := num(c)
		out.CharacterID = &s
	}
	if c := r.BorrowedFrom.Get(); c != 0 {
		s := num(c)
		out.BorrowedFrom = &s
	}
	if s, ok := r.Seconds.Get(); ok {
		t := num(s)
		out.Seconds = &t
	}
	if r.ObservedAt != 0 {
		out.ObservedAt = optMsValue(int64(r.ObservedAt))
	}
	if r.Group == domain.GroupRanked {
		k := strconv.FormatInt(r.Key, 10)
		out.RankValue = &k
	}
	if r.Limit != "" {
		l := r.Limit
		out.Limit = &l
	}
	return out
}

func optMsValue(ms int64) *string {
	s := strconv.FormatInt(ms, 10)
	return &s
}

func formulaName(s industry.FormulaStatus) string {
	if s == industry.Checked {
		return "checked"
	}
	return "not_yet_checked"
}

type materialJSON struct {
	TypeID    uint32     `json:"type_id"`
	Need      string     `json:"need"`
	FromStock string     `json:"from_stock"`
	Stock     figureJSON `json:"stock"`
	Buy       figureJSON `json:"buy"`
	Cost      figureJSON `json:"cost"`
	HasRecipe bool       `json:"has_recipe"`
}

type hubSaleJSON struct {
	HubID         string     `json:"hub_id"`
	Instant       saleJSON   `json:"instant"`
	Listed        saleJSON   `json:"listed"`
	InstantProfit signedJSON `json:"instant_profit"`
	ListedProfit  signedJSON `json:"listed_profit"`
}

type realizedJSON struct {
	Units    string  `json:"units"`
	Gross    string  `json:"gross"`
	Profit   string  `json:"profit"`
	MarginBP *string `json:"margin_bp"`
	SoldAt   string  `json:"sold_at_unix_ms"`
}

type lastSeenJSON struct {
	Invested      *string `json:"invested"`
	Gross         *string `json:"gross"`
	Fees          *string `json:"fees"`
	Profit        *string `json:"profit"`
	ProfitPerHour *string `json:"profit_per_hour"`
	ObservedAt    string  `json:"observed_at_unix_ms"`
	SeenAt        string  `json:"seen_at_unix_ms"`
}

type profitDetailJSON struct {
	profitRowJSON
	Lines    []materialJSON `json:"lines"`
	Hubs     []hubSaleJSON  `json:"hubs"`
	Realized *realizedJSON  `json:"realized"`
	LastSeen *lastSeenJSON  `json:"last_seen"`
}

func profitDetail(r application.ProfitRow) profitDetailJSON {
	out := profitDetailJSON{profitRowJSON: profitRow(r), Lines: []materialJSON{}, Hubs: []hubSaleJSON{}}
	for _, l := range r.Lines {
		out.Lines = append(out.Lines, materialJSON{TypeID: uint32(l.Type), Need: num(l.Need), FromStock: num(l.FromStock), Stock: figure(l.Stock),
			Buy: figure(l.Buy), Cost: figure(l.Cost), HasRecipe: l.HasRecipe})
	}
	for _, h := range r.Hubs {
		out.Hubs = append(out.Hubs, hubSaleJSON{HubID: text(h.Hub), Instant: sale(h.Instant), Listed: sale(h.Listed),
			InstantProfit: signed(h.InstantProfit), ListedProfit: signed(h.ListedProfit)})
	}
	if z := r.Realized; z != nil {
		rj := &realizedJSON{Units: num(z.Units), Gross: text(uint64(z.Gross.Hundredths())), Profit: amountText(z.Profit), SoldAt: strconv.FormatInt(int64(z.SoldAt), 10)}
		if z.HasMargin {
			m := strconv.FormatInt(z.MarginBP, 10)
			rj.MarginBP = &m
		}
		out.Realized = rj
	}
	if s := r.LastSeen; s != nil {
		out.LastSeen = &lastSeenJSON{Invested: optAmount(s.Invested), Gross: optAmount(s.Gross), Fees: optAmount(s.Fees), Profit: optAmount(s.Profit),
			ProfitPerHour: optAmount(s.ProfitPerHour), ObservedAt: strconv.FormatInt(int64(s.ObservedAt), 10), SeenAt: strconv.FormatInt(int64(s.SeenAt), 10)}
	}
	return out
}

type profitListJSON struct {
	Configured    bool            `json:"configured"`
	Formula       string          `json:"formula"`
	Label         string          `json:"label"`
	Objective     string          `json:"objective"`
	Basis         string          `json:"basis"`
	Markets       int             `json:"markets"`
	MarketsLimit  int             `json:"markets_limit"`
	ProductsLimit int             `json:"products_limit"`
	Ranked        []profitRowJSON `json:"ranked"`
	Unranked      []profitRowJSON `json:"unranked"`
	Dismissed     []profitRowJSON `json:"dismissed"`
}

func rowsOut(rows []application.ProfitRow) []profitRowJSON {
	out := make([]profitRowJSON, 0, len(rows))
	for _, r := range rows {
		out = append(out, profitRow(r))
	}
	return out
}

// ---- request helpers

// typeParam reads a type id from the path: plain decimal digits, no leading zero, 1 to 32 bits.
// It answers bad request and reports false otherwise.
func typeParam(w http.ResponseWriter, r *http.Request, name string) (id.Type, bool) {
	n, ok := parseText(r.PathValue(name))
	if !ok || n == 0 || n > 0xFFFFFFFF {
		badRequest(w)
		return 0, false
	}
	return id.Type(n), true
}

// ---- handlers

func (h *Handler) profitList(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	view, ok := readView(w, r.URL.Query())
	if !ok {
		return
	}
	l, err := h.profit.List(r.Context(), a, view)
	if err != nil {
		failure(w, err)
		return
	}
	out := profitListJSON{Configured: l.Configured, Formula: formulaName(l.Formula), Label: l.Label, Objective: string(l.Settings.Objective),
		Basis: string(l.Settings.Basis), Markets: l.Markets, MarketsLimit: application.MaxProfitMarkets, ProductsLimit: application.MaxProfitProducts,
		Ranked: rowsOut(l.Ranked), Unranked: rowsOut(l.Unranked), Dismissed: rowsOut(l.Dismissed)}
	if out.Objective == "" {
		out.Objective = string(application.ObjectiveProfitPerHour)
	}
	if out.Basis == "" {
		out.Basis = string(application.BasisInstant)
	}
	if view.Objective != "" {
		out.Objective = string(view.Objective)
	}
	if view.Basis != "" {
		out.Basis = string(view.Basis)
	}
	write(w, http.StatusOK, out)
}

// readView reads the objective and price basis overrides of one read. A parameter that is present
// must be one of the listed values exactly once.
func readView(w http.ResponseWriter, q url.Values) (application.ProfitView, bool) {
	var v application.ProfitView
	if vals, ok := q["objective"]; ok {
		v.Objective = application.ProfitObjective(vals[0])
		if len(vals) != 1 || !v.Objective.Valid() {
			badRequest(w)
			return v, false
		}
	}
	if vals, ok := q["basis"]; ok {
		v.Basis = application.PriceBasis(vals[0])
		if len(vals) != 1 || !v.Basis.Valid() {
			badRequest(w)
			return v, false
		}
	}
	return v, true
}

func (h *Handler) profitRow(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	product, ok := typeParam(w, r, "product")
	if !ok {
		return
	}
	row, err := h.profit.Row(r.Context(), a, product)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, profitDetail(row))
}

type buildJSON struct {
	Source     string `json:"source"`
	LocationID string `json:"location_id"`
}

type profitListsJSON struct {
	Watchlist []watchJSON `json:"watchlist"`
	Hidden    []uint32    `json:"hidden"`
}

type watchJSON struct {
	ProductID uint32 `json:"product_id"`
	AssumedME uint8  `json:"assumed_me"`
	AssumedTE uint8  `json:"assumed_te"`
	AddedAt   string `json:"added_at_unix_ms"`
}

func listsOut(l application.ProfitLists) profitListsJSON {
	out := profitListsJSON{Watchlist: []watchJSON{}, Hidden: []uint32{}}
	for _, it := range l.Watch {
		out.Watchlist = append(out.Watchlist, watchJSON{ProductID: uint32(it.Product), AssumedME: it.AssumedME, AssumedTE: it.AssumedTE,
			AddedAt: strconv.FormatInt(int64(it.AddedAt), 10)})
	}
	for _, t := range l.Hidden {
		out.Hidden = append(out.Hidden, uint32(t))
	}
	return out
}

type profitSettingsJSON struct {
	Objective        string      `json:"objective"`
	Basis            string      `json:"basis"`
	BatchRuns        uint64      `json:"batch_runs"`
	Hubs             []string    `json:"hubs"`
	ValuationHub     *string     `json:"valuation_hub"`
	Build            *buildJSON  `json:"build"`
	FacilityProfile  *string     `json:"facility_profile"`
	MinMarginBP      *uint64     `json:"min_margin_bp"`
	ExposureCap      *string     `json:"exposure_cap"`
	FeeCharacterID   *string     `json:"fee_character_id"`
	Version          uint64      `json:"version"`
	FacilityProfiles []string    `json:"facility_profiles"`
	Watchlist        []watchJSON `json:"watchlist"`
	Hidden           []uint32    `json:"hidden"`
}

func profitSettingsOut(s application.ProfitSettings, profiles []string, lists application.ProfitLists) profitSettingsJSON {
	l := listsOut(lists)
	out := profitSettingsJSON{Objective: string(s.Objective), Basis: string(s.Basis), BatchRuns: s.BatchRuns, Hubs: []string{},
		ValuationHub: optText(s.ValuationHub), MinMarginBP: s.MinMarginBP, Version: s.Version, FacilityProfiles: []string{},
		Watchlist: l.Watchlist, Hidden: l.Hidden}
	for _, hub := range s.Hubs {
		out.Hubs = append(out.Hubs, text(hub))
	}
	if s.HasBuild {
		out.Build = &buildJSON{Source: s.BuildSource.String(), LocationID: text(s.BuildLocation)}
	}
	if s.FacilityProfile != "" {
		p := s.FacilityProfile
		out.FacilityProfile = &p
	}
	if s.ExposureCap != nil {
		c := strconv.FormatInt(s.ExposureCap.Hundredths(), 10)
		out.ExposureCap = &c
	}
	if c := s.FeeCharacter.Get(); c != 0 {
		t := num(c)
		out.FeeCharacterID = &t
	}
	out.FacilityProfiles = append(out.FacilityProfiles, profiles...)
	return out
}

// settingsView reads what the settings answer needs besides the settings: the profiles and lists.
func (h *Handler) settingsView(w http.ResponseWriter, r *http.Request, a actor.Actor, s application.ProfitSettings) {
	profiles, err := h.profit.FacilityProfileNames(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	lists, err := h.profit.Lists(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, profitSettingsOut(s, profiles, lists))
}

func (h *Handler) profitSettingsGet(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Read(w, r)
	if !ok {
		return
	}
	s, err := h.profit.Settings(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	h.settingsView(w, r, a, s)
}

type profitSettingsBody struct {
	Objective       *string    `json:"objective"`
	Basis           *string    `json:"basis"`
	BatchRuns       *uint64    `json:"batch_runs"`
	Hubs            *[]string  `json:"hubs"`
	ValuationHub    *string    `json:"valuation_hub"`
	Build           *buildBody `json:"build"`
	FacilityProfile *string    `json:"facility_profile"`
	MinMarginBP     *uint64    `json:"min_margin_bp"`
	ExposureCap     *string    `json:"exposure_cap"`
	FeeCharacterID  *string    `json:"fee_character_id"`
	Version         *uint64    `json:"version"`
}

type buildBody struct {
	Source     *string `json:"source"`
	LocationID *string `json:"location_id"`
}

// readSettings turns a body into settings, or answers bad request. Every member but the nullable
// ones is required; null and absent both mean "not set".
func readSettings(w http.ResponseWriter, r *http.Request) (application.ProfitSettings, uint64, bool) {
	var b profitSettingsBody
	if !decode(w, r, &b) || b.Objective == nil || b.Basis == nil || b.BatchRuns == nil || b.Hubs == nil || b.Version == nil || len(*b.Hubs) > application.MaxProfitHubs {
		badRequest(w)
		return application.ProfitSettings{}, 0, false
	}
	s := application.ProfitSettings{Objective: application.ProfitObjective(*b.Objective), Basis: application.PriceBasis(*b.Basis), BatchRuns: *b.BatchRuns,
		MinMarginBP: b.MinMarginBP}
	for _, raw := range *b.Hubs {
		hub, ok := parseText(raw)
		if !ok {
			badRequest(w)
			return s, 0, false
		}
		s.Hubs = append(s.Hubs, hub)
	}
	if b.ValuationHub != nil {
		v, ok := parseText(*b.ValuationHub)
		if !ok {
			badRequest(w)
			return s, 0, false
		}
		s.ValuationHub = v
	}
	if b.Build != nil {
		if b.Build.Source == nil || b.Build.LocationID == nil {
			badRequest(w)
			return s, 0, false
		}
		src, err := inventory.ParseSource(*b.Build.Source)
		loc, ok := parseText(*b.Build.LocationID)
		if err != nil || !ok {
			badRequest(w)
			return s, 0, false
		}
		s.HasBuild, s.BuildSource, s.BuildLocation = true, src, loc
	}
	if b.FacilityProfile != nil {
		s.FacilityProfile = *b.FacilityProfile
	}
	if b.ExposureCap != nil {
		n, ok := parseText(*b.ExposureCap)
		if !ok || n > 1<<62 {
			badRequest(w)
			return s, 0, false
		}
		c, err := money.NewPrice(int64(n))
		if err != nil {
			badRequest(w)
			return s, 0, false
		}
		s.ExposureCap = &c
	}
	if b.FeeCharacterID != nil {
		n, ok := parseText(*b.FeeCharacterID)
		if !ok || n == 0 || n > 1<<63-1 {
			badRequest(w)
			return s, 0, false
		}
		s.FeeCharacter = id.NewCharacter(n)
	}
	return s, *b.Version, true
}

func (h *Handler) profitSettingsPut(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	s, version, ok := readSettings(w, r)
	if !ok {
		return
	}
	v, err := h.profit.SaveSettings(r.Context(), a, s, version)
	if err != nil {
		failure(w, err)
		return
	}
	saved, err := h.profit.Settings(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	saved.Version = v
	h.settingsView(w, r, a, saved)
}

// listsAnswer writes the pilot's lists after a change to one of them.
func (h *Handler) listsAnswer(w http.ResponseWriter, r *http.Request, a actor.Actor) {
	l, err := h.profit.Lists(r.Context(), a)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, listsOut(l))
}

type watchBody struct {
	Product   *uint32 `json:"product_id"`
	AssumedME *uint64 `json:"assumed_me"`
	AssumedTE *uint64 `json:"assumed_te"`
}

func (h *Handler) profitWatch(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var b watchBody
	if !decode(w, r, &b) || b.Product == nil || *b.Product == 0 {
		badRequest(w)
		return
	}
	item := application.ProfitWatchItem{Product: id.Type(*b.Product)}
	for _, e := range []struct {
		in  *uint64
		out *uint8
	}{{b.AssumedME, &item.AssumedME}, {b.AssumedTE, &item.AssumedTE}} {
		if e.in == nil {
			continue
		}
		if *e.in > 0xFF {
			// It fits no byte: refuse it here with the same sentence the use case gives for a range.
			write(w, http.StatusBadRequest, map[string]string{"error": "invalid_watch", "message": "The assumed ME is 0 to 10 and the assumed TE 0 to 20."})
			return
		}
		*e.out = uint8(*e.in)
	}
	if err := h.profit.Watch(r.Context(), a, item); err != nil {
		var invalid application.Invalid
		if errors.As(err, &invalid) {
			write(w, http.StatusBadRequest, map[string]string{"error": "invalid_watch", "message": string(invalid)})
			return
		}
		failure(w, err)
		return
	}
	h.listsAnswer(w, r, a)
}

func (h *Handler) profitUnwatch(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	product, ok := typeParam(w, r, "product")
	if !ok {
		return
	}
	if err := h.profit.Unwatch(r.Context(), a, product); err != nil {
		failure(w, err)
		return
	}
	h.listsAnswer(w, r, a)
}

type hideBody struct {
	Blueprint *uint32 `json:"blueprint_id"`
}

func (h *Handler) profitHide(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var b hideBody
	if !decode(w, r, &b) || b.Blueprint == nil || *b.Blueprint == 0 {
		badRequest(w)
		return
	}
	if err := h.profit.Hide(r.Context(), a, id.Type(*b.Blueprint)); err != nil {
		failure(w, err)
		return
	}
	h.listsAnswer(w, r, a)
}

func (h *Handler) profitUnhide(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	bp, ok := typeParam(w, r, "blueprint")
	if !ok {
		return
	}
	if err := h.profit.Unhide(r.Context(), a, bp); err != nil {
		failure(w, err)
		return
	}
	h.listsAnswer(w, r, a)
}

type dismissBody struct {
	Product *uint32 `json:"product_id"`
}

func (h *Handler) profitDismiss(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	var b dismissBody
	if !decode(w, r, &b) || b.Product == nil || *b.Product == 0 {
		badRequest(w)
		return
	}
	if err := h.profit.Dismiss(r.Context(), a, id.Type(*b.Product)); err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, struct{}{})
}

func (h *Handler) profitRestore(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	product, ok := typeParam(w, r, "product")
	if !ok {
		return
	}
	if err := h.profit.Restore(r.Context(), a, product); err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, struct{}{})
}

func (h *Handler) profitSeen(w http.ResponseWriter, r *http.Request) {
	a, ok := h.auth.Mutate(w, r)
	if !ok {
		return
	}
	product, ok := typeParam(w, r, "product")
	if !ok {
		return
	}
	recorded, err := h.profit.MarkSeen(r.Context(), a, product)
	if err != nil {
		failure(w, err)
		return
	}
	write(w, http.StatusOK, map[string]bool{"recorded": recorded})
}
