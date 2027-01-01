package web_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

// L04 T8: the profit finder routes. The console is a fake that records what it was asked, so these
// tests prove the adapter alone: the session and token rules, what is read from the request, the
// error codes and the wire form. The real use cases over the real modules are in internal/app.

type profitFake struct {
	list     application.ProfitList
	row      application.ProfitRow
	settings application.ProfitSettings
	profiles []string
	lists    application.ProfitLists
	seen     bool
	err      error
	ws       id.Workspace
	calls    []string
	view     application.ProfitView
	saved    application.ProfitSettings
	version  uint64
	item     application.ProfitWatchItem
}

func (c *profitFake) note(a actor.Actor, format string, args ...any) {
	c.ws = a.Workspace()
	c.calls = append(c.calls, fmt.Sprintf(format, args...))
}

func (c *profitFake) List(_ context.Context, a actor.Actor, v application.ProfitView) (application.ProfitList, error) {
	c.note(a, "list")
	c.view = v
	return c.list, c.err
}
func (c *profitFake) Row(_ context.Context, a actor.Actor, p id.Type) (application.ProfitRow, error) {
	c.note(a, "row %d", p)
	return c.row, c.err
}
func (c *profitFake) Settings(_ context.Context, a actor.Actor) (application.ProfitSettings, error) {
	c.note(a, "settings")
	return c.settings, c.err
}
func (c *profitFake) FacilityProfileNames(_ context.Context, a actor.Actor) ([]string, error) {
	c.note(a, "profiles")
	return c.profiles, c.err
}
func (c *profitFake) SaveSettings(_ context.Context, a actor.Actor, s application.ProfitSettings, v uint64) (uint64, error) {
	c.note(a, "save v%d", v)
	c.saved, c.version = s, v
	if c.err != nil {
		return 0, c.err
	}
	c.settings = s
	c.settings.Version = v + 1
	return v + 1, nil
}
func (c *profitFake) Lists(_ context.Context, a actor.Actor) (application.ProfitLists, error) {
	c.note(a, "lists")
	return c.lists, c.err
}
func (c *profitFake) Watch(_ context.Context, a actor.Actor, it application.ProfitWatchItem) error {
	c.note(a, "watch %d me%d te%d", it.Product, it.AssumedME, it.AssumedTE)
	c.item = it
	return c.err
}
func (c *profitFake) Unwatch(_ context.Context, a actor.Actor, p id.Type) error {
	c.note(a, "unwatch %d", p)
	return c.err
}
func (c *profitFake) Hide(_ context.Context, a actor.Actor, p id.Type) error {
	c.note(a, "hide %d", p)
	return c.err
}
func (c *profitFake) Unhide(_ context.Context, a actor.Actor, p id.Type) error {
	c.note(a, "unhide %d", p)
	return c.err
}
func (c *profitFake) Dismiss(_ context.Context, a actor.Actor, p id.Type) error {
	c.note(a, "dismiss %d", p)
	return c.err
}
func (c *profitFake) Restore(_ context.Context, a actor.Actor, p id.Type) error {
	c.note(a, "restore %d", p)
	return c.err
}
func (c *profitFake) MarkSeen(_ context.Context, a actor.Actor, p id.Type) (bool, error) {
	c.note(a, "seen %d", p)
	return c.seen, c.err
}

func sendProfit(t *testing.T, c *profitFake, method, path, ws, body string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, nil).WithProfit(c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
		r.Header.Set("X-Test-Token", "t")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func amount(t *testing.T, h int64) money.Amount {
	t.Helper()
	a, err := money.NewAmount(h)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

const base = "/api/v1/planning/profit"

// profitRows: a ranked row with every part known, and an unranked one whose cost is unknown.
func profitRows(t *testing.T) (ranked, unknown application.ProfitRow) {
	t.Helper()
	gross := domain.CompleteFigure(price(t, 9_000_000), true)
	fees := domain.CompleteFigure(price(t, 450_000), true)
	haul := domain.CompleteFigure(price(t, 0), true)
	sale := domain.Sale{Basis: domain.SaleInstant, Gross: gross, Fees: fees, Hauling: haul,
		Net:        domain.CompleteSigned(amount(t, 8_550_000), true),
		BeforeFees: domain.CompleteSigned(amount(t, 9_000_000), true)}
	listed := sale
	listed.Basis = domain.SaleListed
	invested := domain.CompleteFigure(price(t, 6_000_000), true)
	profit := domain.CompleteSigned(amount(t, 2_550_000), true)
	ranked = application.ProfitRow{
		Product: 1230, Group: domain.GroupRanked, Quality: domain.QualityComplete, Formula: industry.NotYetChecked, Label: industry.FormulaUncheckedLabel,
		Owned: true, CanBuild: true, Blueprint: 1231, Character: id.NewCharacter(90000001), ME: 10, TE: 20, Runs: 10, Units: 10, Absorbed: 10, Hub: 60003760,
		Materials: domain.CompleteFigure(price(t, 5_000_000), true), Install: domain.CompleteFigure(price(t, 1_000_000), true), Invested: invested,
		Lines: []application.ProfitMaterial{{Type: 34, Need: 900, FromStock: 100, Stock: domain.CompleteFigure(price(t, 50_000), true),
			Buy: domain.CompleteFigure(price(t, 4_950_000), true), Cost: domain.CompleteFigure(price(t, 5_000_000), true), HasRecipe: true}},
		PartsWithRecipe: 1, Seconds: money.Known(uint64(36000)), Sale: sale, Other: listed, Profit: profit,
		OtherProfit: domain.CompleteSigned(amount(t, 2_400_000), true), BeforeFees: domain.CompleteSigned(amount(t, 3_000_000), true),
		Figures:    domain.ComputeFigures(amount(t, 2_550_000), price(t, 6_000_000), money.Known(uint64(36000)), money.Known(uint64(10_000_000))),
		Hubs:       []application.ProfitHubSale{{Hub: 60003760, Instant: sale, Listed: listed, InstantProfit: profit, ListedProfit: domain.CompleteSigned(amount(t, 2_400_000), true)}},
		ObservedAt: clock.Millis(1_800_000_000_000), Key: 255_000,
		Realized: &application.ProfitRealized{Units: 5, Gross: price(t, 4_000_000), Profit: amount(t, -100_000), MarginBP: -250, HasMargin: true, SoldAt: 1_799_000_000_000},
	}
	unknown = application.ProfitRow{
		Product: 1300, Group: domain.GroupCannotTell, Reasons: []domain.Reason{domain.ReasonNoFacilityProfile}, Quality: domain.QualityUnknown,
		Formula: industry.NotYetChecked, Label: industry.FormulaUncheckedLabel, Watched: true, ME: 0, TE: 0, Runs: 10, Units: 10,
		BorrowedFrom: id.NewCharacter(90000003),
		Materials:    domain.UnknownFigure(domain.ReasonNoPrice), Install: domain.UnknownFigure(domain.ReasonNoFacilityProfile),
		Invested: domain.UnknownFigure(domain.ReasonNoPrice), Profit: domain.UnknownSigned(domain.ReasonNoPrice),
		OtherProfit: domain.UnknownSigned(domain.ReasonNoPrice), BeforeFees: domain.UnknownSigned(domain.ReasonNoPrice),
		Figures: domain.Figures{},
		Sale:    domain.Sale{Basis: domain.SaleInstant, Gross: domain.UnknownFigure(domain.ReasonNoPrice), Fees: domain.UnknownFigure(domain.ReasonNoFeeRate)},
	}
	return ranked, unknown
}

func TestEveryFinderRouteNeedsTheSessionAndEveryWriteTheToken(t *testing.T) {
	for _, r := range []struct{ method, path, body string }{
		{"GET", base, ""}, {"GET", base + "/1230", ""}, {"GET", base + "/settings", ""},
		{"PUT", base + "/settings", `{}`}, {"POST", base + "/watch", `{}`}, {"DELETE", base + "/watch/1230", ""},
		{"POST", base + "/hidden", `{}`}, {"DELETE", base + "/hidden/1231", ""},
		{"POST", base + "/dismissed", `{}`}, {"DELETE", base + "/dismissed/1230", ""}, {"POST", base + "/1230/seen", ""},
	} {
		c := &profitFake{}
		if w := sendProfit(t, c, r.method, r.path, "", r.body); w.Code != 401 {
			t.Errorf("%s %s without a session: %d", r.method, r.path, w.Code)
		}
		if r.method != "GET" {
			// Session but no token: the handler of a write must use Mutate.
			h, _ := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, nil).WithProfit(c).Mounts()...)
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("X-Test-Workspace", id.Random{}.Hex())
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != 403 {
				t.Errorf("%s %s without the token: %d", r.method, r.path, w.Code)
			}
		}
		if len(c.calls) != 0 {
			t.Errorf("%s %s reached the use case without a session or token: %v", r.method, r.path, c.calls)
		}
	}
}

func TestTheFinderRoutesAreAbsentWithoutAConsole(t *testing.T) {
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, nil).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", base, nil)
	r.Header.Set("X-Test-Workspace", id.Random{}.Hex())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("planning off: %d", w.Code)
	}
}

func TestTheListShowsEveryRowWithItsFormulaLabelAndExactMoneyAsText(t *testing.T) {
	ranked, unknown := profitRows(t)
	c := &profitFake{list: application.ProfitList{Configured: true, Formula: industry.NotYetChecked, Label: industry.FormulaUncheckedLabel,
		Settings: application.ProfitSettings{Objective: application.ObjectiveMargin, Basis: application.BasisListed}, Markets: 12,
		Ranked: []application.ProfitRow{ranked}, Unranked: []application.ProfitRow{unknown}, Dismissed: []application.ProfitRow{unknown}}}
	ws := id.Random{}.Hex()
	w := sendProfit(t, c, http.MethodGet, base+"?objective=batch_profit&basis=instant", ws, "")
	body := decode(t, w)
	if w.Code != 200 || c.ws.String() != ws || c.view.Objective != application.ObjectiveBatchProfit || c.view.Basis != application.BasisInstant {
		t.Fatalf("%d %s view %+v", w.Code, w.Body, c.view)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%v", w.Header())
	}
	// The effective view is echoed; the page shows what the list was ranked by.
	if body["configured"] != true || body["formula"] != "not_yet_checked" || body["label"] != industry.FormulaUncheckedLabel ||
		body["objective"] != "batch_profit" || body["basis"] != "instant" || body["markets"] != float64(12) ||
		body["markets_limit"] != float64(application.MaxProfitMarkets) || body["products_limit"] != float64(application.MaxProfitProducts) {
		t.Fatalf("%s", w.Body)
	}
	for _, group := range []string{"ranked", "unranked", "dismissed"} {
		for i, raw := range body[group].([]any) {
			row := raw.(map[string]any)
			if row["formula"] != "not_yet_checked" || row["label"] != industry.FormulaUncheckedLabel {
				t.Fatalf("%s row %d has no formula label: %v", group, i, row)
			}
			if _, ok := row["lines"]; ok {
				t.Fatalf("a list row carries no detail: %v", row)
			}
		}
	}
	r := body["ranked"].([]any)[0].(map[string]any)
	if r["product_id"] != float64(1230) || r["group"] != "ranked" || r["quality"] != "complete" || r["invested"].(map[string]any)["total"] != "6000000" ||
		r["profit"].(map[string]any)["amount"] != "2550000" || r["units"] != "10" || r["runs"] != "10" || r["hub_id"] != "60003760" ||
		r["rank_value"] != "255000" || r["seconds"] != "36000" || r["blueprint_id"] != float64(1231) || r["character_id"] != "90000001" ||
		r["me"] != float64(10) || r["te"] != float64(20) || r["owned"] != true || r["can_build"] != true || r["parts_with_recipe"] != float64(1) {
		t.Fatalf("ranked row: %v", r)
	}
	figs := r["figures"].(map[string]any)
	if figs["profit_per_hour"].(map[string]any)["value"] != "255000" || figs["margin_bp"].(map[string]any)["value"] != "4250" ||
		figs["profit_per_m3"].(map[string]any)["value"] != "255000" {
		t.Fatalf("figures: %v", figs)
	}
	sale := r["sale"].(map[string]any)
	if sale["basis"] != "instant" || sale["gross"].(map[string]any)["total"] != "9000000" || sale["net"].(map[string]any)["amount"] != "8550000" {
		t.Fatalf("sale: %v", sale)
	}
	// An unknown part is null and named, never zero.
	u := body["unranked"].([]any)[0].(map[string]any)
	inv := u["invested"].(map[string]any)
	if u["group"] != "cannot_tell" || !reflect.DeepEqual(u["reasons"], []any{"no_facility_profile"}) || inv["state"] != "unknown" || inv["total"] != nil ||
		u["profit"].(map[string]any)["amount"] != nil || u["rank_value"] != nil || u["seconds"] != nil || u["hub_id"] != nil || u["blueprint_id"] != nil ||
		u["character_id"] != nil || u["watched"] != true || u["borrowed_from_character_id"] != "90000003" || r["borrowed_from_character_id"] != nil {
		t.Fatalf("unknown row: %v", u)
	}
	for _, m := range []string{"profit_per_hour", "margin_bp", "profit_per_m3"} {
		metric := u["figures"].(map[string]any)[m].(map[string]any)
		if metric["value"] != nil {
			t.Fatalf("%s of an unknown row: %v", m, metric)
		}
	}
}

func TestANewWorkspaceGetsAnEmptyConfiguredFalseListAndACheckedFormulaHasNoLabel(t *testing.T) {
	c := &profitFake{list: application.ProfitList{Formula: industry.Checked}}
	w := sendProfit(t, c, http.MethodGet, base, id.Random{}.Hex(), "")
	body := decode(t, w)
	if w.Code != 200 || body["configured"] != false || body["formula"] != "checked" || body["label"] != "" ||
		len(body["ranked"].([]any)) != 0 || len(body["unranked"].([]any)) != 0 || len(body["dismissed"].([]any)) != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if body["objective"] != "profit_per_hour" || body["basis"] != "instant" {
		t.Fatalf("the defaults are echoed: %s", w.Body)
	}
}

func TestABadViewIsRefusedBeforeTheUseCase(t *testing.T) {
	for _, q := range []string{"?objective=best", "?basis=cheap", "?objective=", "?basis=", "?objective=margin&objective=margin"} {
		c := &profitFake{}
		w := sendProfit(t, c, http.MethodGet, base+q, id.Random{}.Hex(), "")
		if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Errorf("%s: %d %s %v", q, w.Code, w.Body, c.calls)
		}
	}
}

func TestOneRowShowsEveryInputTheHubsTheRealizedSaleAndWhatWasSeen(t *testing.T) {
	ranked, _ := profitRows(t)
	ranked.LastSeen = &application.ProfitSeen{Product: 1230, Invested: money.Known(amount(t, 5_900_000)), Gross: money.Known(amount(t, 8_000_000)),
		Fees: money.Unknown[money.Amount](), Profit: money.Known(amount(t, -100)), ProfitPerHour: money.Unknown[money.Amount](),
		ObservedAt: 1_799_999_000_000, SeenAt: 1_799_999_500_000}
	c := &profitFake{row: ranked}
	w := sendProfit(t, c, http.MethodGet, base+"/1230", id.Random{}.Hex(), "")
	body := decode(t, w)
	if w.Code != 200 || c.calls[0] != "row 1230" {
		t.Fatalf("%d %s %v", w.Code, w.Body, c.calls)
	}
	if body["formula"] != "not_yet_checked" || body["label"] != industry.FormulaUncheckedLabel || body["product_id"] != float64(1230) {
		t.Fatalf("%s", w.Body)
	}
	line := body["lines"].([]any)[0].(map[string]any)
	if line["type_id"] != float64(34) || line["need"] != "900" || line["from_stock"] != "100" || line["has_recipe"] != true ||
		line["cost"].(map[string]any)["total"] != "5000000" || line["stock"].(map[string]any)["total"] != "50000" {
		t.Fatalf("line: %v", line)
	}
	hub := body["hubs"].([]any)[0].(map[string]any)
	if hub["hub_id"] != "60003760" || hub["instant"].(map[string]any)["basis"] != "instant" || hub["listed"].(map[string]any)["basis"] != "listed" ||
		hub["instant_profit"].(map[string]any)["amount"] != "2550000" {
		t.Fatalf("hub: %v", hub)
	}
	rz := body["realized"].(map[string]any)
	if rz["units"] != "5" || rz["gross"] != "4000000" || rz["profit"] != "-100000" || rz["margin_bp"] != "-250" || rz["sold_at_unix_ms"] != "1799000000000" {
		t.Fatalf("realized: %v", rz)
	}
	ls := body["last_seen"].(map[string]any)
	if ls["invested"] != "5900000" || ls["fees"] != nil || ls["profit"] != "-100" || ls["profit_per_hour"] != nil ||
		ls["observed_at_unix_ms"] != "1799999000000" || ls["seen_at_unix_ms"] != "1799999500000" {
		t.Fatalf("last seen: %v", ls)
	}
	// No earlier view and no realized sale are null, not empty objects.
	ranked.LastSeen, ranked.Realized = nil, nil
	c.row = ranked
	body = decode(t, sendProfit(t, c, http.MethodGet, base+"/1230", id.Random{}.Hex(), ""))
	if body["last_seen"] != nil || body["realized"] != nil {
		t.Fatalf("%v", body)
	}
}

func TestAProductInThePathMustBeAPlainTypeIDAndAForeignOneIsNotFound(t *testing.T) {
	for _, p := range []string{"abc", "-1", "0", "4294967296", "01", "1.5"} {
		c := &profitFake{}
		if w := sendProfit(t, c, http.MethodGet, base+"/"+p, id.Random{}.Hex(), ""); w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Errorf("GET %s: %d %s", p, w.Code, w.Body)
		}
	}
	c := &profitFake{err: application.ErrNotFound}
	w := sendProfit(t, c, http.MethodGet, base+"/1230", id.Random{}.Hex(), "")
	if w.Code != 404 || decode(t, w)["error"] != "not_found" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestTheSettingsShowEveryChoiceTheListListsAndTheFacilityProfiles(t *testing.T) {
	cap := money.Price{}
	cap, _ = money.NewPrice(5_000_000_000)
	margin := uint64(500)
	c := &profitFake{profiles: []string{"Main", "Alt"},
		settings: application.ProfitSettings{Objective: application.ObjectiveProfitPerM3, Basis: application.BasisListed, BatchRuns: 25,
			Hubs: []uint64{60003760, 60008494}, ValuationHub: 60003760, HasBuild: true, BuildSource: inventory.CharacterSource(id.NewCharacter(7)), BuildLocation: 60000004,
			FacilityProfile: "Main", MinMarginBP: &margin, ExposureCap: &cap, Version: 3, FeeCharacter: id.NewCharacter(90_000_002)},
		lists: application.ProfitLists{Watch: []application.ProfitWatchItem{{Product: 1300, AssumedME: 5, AssumedTE: 10, AddedAt: 1_800_000_000_000}}, Hidden: []id.Type{2002, 2003}}}
	w := sendProfit(t, c, http.MethodGet, base+"/settings", id.Random{}.Hex(), "")
	body := decode(t, w)
	want := map[string]any{"objective": "profit_per_m3", "basis": "listed", "batch_runs": float64(25), "hubs": []any{"60003760", "60008494"},
		"valuation_hub": "60003760", "build": map[string]any{"source": "character:7", "location_id": "60000004"}, "facility_profile": "Main",
		"min_margin_bp": float64(500), "exposure_cap": "5000000000", "fee_character_id": "90000002", "version": float64(3), "facility_profiles": []any{"Main", "Alt"},
		"hidden":    []any{float64(2002), float64(2003)},
		"watchlist": []any{map[string]any{"product_id": float64(1300), "assumed_me": float64(5), "assumed_te": float64(10), "added_at_unix_ms": "1800000000000"}}}
	for k, v := range want {
		if !reflect.DeepEqual(body[k], v) {
			t.Errorf("%s: got %#v want %#v", k, body[k], v)
		}
	}
	if len(body) != len(want) || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Nothing chosen: null, and the lists are empty arrays.
	c = &profitFake{settings: application.DefaultProfitSettings()}
	body = decode(t, sendProfit(t, c, http.MethodGet, base+"/settings", id.Random{}.Hex(), ""))
	if body["valuation_hub"] != nil || body["build"] != nil || body["facility_profile"] != nil || body["min_margin_bp"] != nil || body["exposure_cap"] != nil || body["fee_character_id"] != nil ||
		body["version"] != float64(0) || len(body["hubs"].([]any)) != 0 || len(body["watchlist"].([]any)) != 0 || len(body["hidden"].([]any)) != 0 || len(body["facility_profiles"].([]any)) != 0 {
		t.Fatalf("%v", body)
	}
}

const settingsPut = `{"objective":"margin","basis":"listed","batch_runs":30,"hubs":["60003760"],"valuation_hub":"60003760",` +
	`"build":{"source":"manual","location_id":"60000004"},"facility_profile":"Main","min_margin_bp":250,"exposure_cap":"100000","fee_character_id":"90000003","version":2}`

func TestSavingTheSettingsPassesTheVersionAndAnswersTheSavedOnes(t *testing.T) {
	c := &profitFake{profiles: []string{"Main"}}
	w := sendProfit(t, c, http.MethodPut, base+"/settings", id.Random{}.Hex(), settingsPut)
	body := decode(t, w)
	s := c.saved
	if w.Code != 200 || c.version != 2 || s.Objective != application.ObjectiveMargin || s.Basis != application.BasisListed || s.BatchRuns != 30 ||
		!reflect.DeepEqual(s.Hubs, []uint64{60003760}) || s.ValuationHub != 60003760 || !s.HasBuild || s.BuildSource != inventory.ManualSource() || s.BuildLocation != 60000004 ||
		s.FacilityProfile != "Main" || s.MinMarginBP == nil || *s.MinMarginBP != 250 || s.ExposureCap == nil || s.ExposureCap.Hundredths() != 100000 || s.FeeCharacter != id.NewCharacter(90_000_003) {
		t.Fatalf("%d %s saved %+v", w.Code, w.Body, s)
	}
	if body["version"] != float64(3) || body["objective"] != "margin" {
		t.Fatalf("%s", w.Body)
	}
	// Null and absent both mean "not set".
	c = &profitFake{}
	w = sendProfit(t, c, http.MethodPut, base+"/settings", id.Random{}.Hex(),
		`{"objective":"profit_per_hour","basis":"instant","batch_runs":10,"hubs":[],"valuation_hub":null,"build":null,"facility_profile":null,"min_margin_bp":null,"exposure_cap":null,"fee_character_id":null,"version":0}`)
	if w.Code != 200 || c.saved.HasBuild || c.saved.MinMarginBP != nil || c.saved.ExposureCap != nil || c.saved.ValuationHub != 0 || c.saved.FacilityProfile != "" || c.saved.FeeCharacter != (id.Character{}) || c.version != 0 {
		t.Fatalf("%d %s %+v", w.Code, w.Body, c.saved)
	}
}

func TestASettingsBodyThatIsNotExactlyRightIsRefusedBeforeTheUseCase(t *testing.T) {
	ok := map[string]string{"objective": `"margin"`, "basis": `"instant"`, "batch_runs": `10`, "hubs": `["60003760"]`, "valuation_hub": `"60003760"`, "version": `1`}
	build := func(over map[string]string, drop string) string {
		var parts []string
		for _, k := range []string{"objective", "basis", "batch_runs", "hubs", "valuation_hub", "version"} {
			v := ok[k]
			if o, has := over[k]; has {
				v = o
			}
			if k != drop {
				parts = append(parts, fmt.Sprintf("%q:%s", k, v))
			}
		}
		for k, v := range over {
			if _, known := ok[k]; !known {
				parts = append(parts, fmt.Sprintf("%q:%s", k, v))
			}
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	cases := map[string]string{
		"no objective":                build(nil, "objective"),
		"no basis":                    build(nil, "basis"),
		"no batch runs":               build(nil, "batch_runs"),
		"no hubs":                     build(nil, "hubs"),
		"no version":                  build(nil, "version"),
		"objective as number":         build(map[string]string{"objective": `1`}, ""),
		"batch runs as text":          build(map[string]string{"batch_runs": `"10"`}, ""),
		"batch runs negative":         build(map[string]string{"batch_runs": `-1`}, ""),
		"batch runs fraction":         build(map[string]string{"batch_runs": `1.5`}, ""),
		"hub as number":               build(map[string]string{"hubs": `[60003760]`}, ""),
		"hub with a sign":             build(map[string]string{"hubs": `["-1"]`}, ""),
		"more than three hubs":        build(map[string]string{"hubs": `["1","2","3","4"]`}, ""),
		"valuation as number":         build(map[string]string{"valuation_hub": `1`}, ""),
		"version as text":             build(map[string]string{"version": `"1"`}, ""),
		"an unknown member":           build(map[string]string{"extra": `1`}, ""),
		"a bad source":                build(map[string]string{"build": `{"source":"corp:1","location_id":"1"}`}, ""),
		"a build with no place":       build(map[string]string{"build": `{"source":"manual"}`}, ""),
		"a build extra member":        build(map[string]string{"build": `{"source":"manual","location_id":"1","x":1}`}, ""),
		"a cap as number":             build(map[string]string{"exposure_cap": `100`}, ""),
		"a cap above int64":           build(map[string]string{"exposure_cap": `"99999999999999999999"`}, ""),
		"a fee character as a number": build(map[string]string{"fee_character_id": `90000003`}, ""),
		"a fee character of zero":     build(map[string]string{"fee_character_id": `"0"`}, ""),
		"a fee character with a sign": build(map[string]string{"fee_character_id": `"-5"`}, ""),
		"a margin as text":            build(map[string]string{"min_margin_bp": `"5"`}, ""),
		"a negative margin":           build(map[string]string{"min_margin_bp": `-5`}, ""),
		"empty":                       ``,
		"not json":                    `nope`,
	}
	for name, body := range cases {
		c := &profitFake{}
		w := sendProfit(t, c, http.MethodPut, base+"/settings", id.Random{}.Hex(), body)
		if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Errorf("%s: %d %s calls %v", name, w.Code, w.Body, c.calls)
		}
	}
}

func TestWatchingAnItemTakesTheAssumedEfficienciesAndAnswersTheLists(t *testing.T) {
	c := &profitFake{lists: application.ProfitLists{Watch: []application.ProfitWatchItem{{Product: 1300, AssumedME: 5, AssumedTE: 10, AddedAt: 5}}}}
	ws := id.Random{}.Hex()
	w := sendProfit(t, c, http.MethodPost, base+"/watch", ws, `{"product_id":1300,"assumed_me":5,"assumed_te":10}`)
	body := decode(t, w)
	if w.Code != 200 || c.item.Product != 1300 || c.item.AssumedME != 5 || c.item.AssumedTE != 10 || c.ws.String() != ws ||
		len(body["watchlist"].([]any)) != 1 || len(body["hidden"].([]any)) != 0 {
		t.Fatalf("%d %s %+v", w.Code, w.Body, c.item)
	}
	// ME and TE default to 0 and 0.
	c = &profitFake{}
	if w := sendProfit(t, c, http.MethodPost, base+"/watch", ws, `{"product_id":1300}`); w.Code != 200 || c.item.AssumedME != 0 || c.item.AssumedTE != 0 {
		t.Fatalf("%d %s %+v", w.Code, w.Body, c.item)
	}
	for name, body := range map[string]string{"no product": `{}`, "product as text": `{"product_id":"1"}`, "zero product": `{"product_id":0}`,
		"product over 32 bits": `{"product_id":4294967296}`, "unknown member": `{"product_id":1,"x":1}`, "me as text": `{"product_id":1,"assumed_me":"1"}`,
		"negative te": `{"product_id":1,"assumed_te":-1}`, "empty": ``} {
		c := &profitFake{}
		if w := sendProfit(t, c, http.MethodPost, base+"/watch", ws, body); w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Errorf("%s: %d %s %v", name, w.Code, w.Body, c.calls)
		}
	}
	// An efficiency that fits no byte is refused with the watch's own code, without asking the use case.
	c = &profitFake{}
	w = sendProfit(t, c, http.MethodPost, base+"/watch", ws, `{"product_id":1,"assumed_me":256}`)
	if w.Code != 400 || decode(t, w)["error"] != "invalid_watch" || len(c.calls) != 0 {
		t.Fatalf("%d %s %v", w.Code, w.Body, c.calls)
	}
}

func TestEveryListWriteCallsItsUseCaseOnceWithTheIdOfThePathOrBody(t *testing.T) {
	ws := id.Random{}.Hex()
	for _, tc := range []struct{ method, path, body, call string }{
		{"DELETE", base + "/watch/1300", "", "unwatch 1300"},
		{"POST", base + "/hidden", `{"blueprint_id":2002}`, "hide 2002"},
		{"DELETE", base + "/hidden/2002", "", "unhide 2002"},
		{"POST", base + "/dismissed", `{"product_id":1230}`, "dismiss 1230"},
		{"DELETE", base + "/dismissed/1230", "", "restore 1230"},
		{"POST", base + "/1230/seen", "", "seen 1230"},
	} {
		c := &profitFake{seen: true}
		w := sendProfit(t, c, tc.method, tc.path, ws, tc.body)
		if w.Code != 200 || !reflect.DeepEqual(c.calls[:1], []string{tc.call}) {
			t.Fatalf("%s %s: %d %s calls %v", tc.method, tc.path, w.Code, w.Body, c.calls)
		}
		if c.calls[0] != tc.call || c.ws.String() != ws {
			t.Fatalf("%s %s: calls %v ws %v", tc.method, tc.path, c.calls, c.ws)
		}
	}
	// The seen mark says whether it wrote; the others answer an empty object or the lists.
	c := &profitFake{seen: true}
	if b := decode(t, sendProfit(t, c, "POST", base+"/1230/seen", ws, "")); b["recorded"] != true {
		t.Fatalf("%v", b)
	}
	c = &profitFake{seen: false}
	if b := decode(t, sendProfit(t, c, "POST", base+"/1230/seen", ws, "")); b["recorded"] != false {
		t.Fatalf("%v", b)
	}
	c = &profitFake{}
	if b := decode(t, sendProfit(t, c, "POST", base+"/dismissed", ws, `{"product_id":1230}`)); len(b) != 0 {
		t.Fatalf("dismiss answers an empty object: %v", b)
	}
	c = &profitFake{lists: application.ProfitLists{Hidden: []id.Type{2002}}}
	if b := decode(t, sendProfit(t, c, "POST", base+"/hidden", ws, `{"blueprint_id":2002}`)); len(b["hidden"].([]any)) != 1 {
		t.Fatalf("hide answers the lists: %v", b)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", base + "/hidden", `{}`}, {"POST", base + "/hidden", `{"blueprint_id":"1"}`}, {"POST", base + "/dismissed", `{"product_id":0}`},
		{"POST", base + "/dismissed", `{"product_id":1,"x":1}`}, {"DELETE", base + "/watch/x", ""}, {"DELETE", base + "/hidden/0", ""},
		{"DELETE", base + "/dismissed/-1", ""}, {"POST", base + "/x/seen", ""}, {"POST", base + "/0/seen", ""},
	} {
		c := &profitFake{}
		if w := sendProfit(t, c, tc.method, tc.path, ws, tc.body); w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Errorf("%s %s %s: %d %s %v", tc.method, tc.path, tc.body, w.Code, w.Body, c.calls)
		}
	}
}

func TestErrorCodesAreStableAndCarryNoCause(t *testing.T) {
	secret := "pq: password authentication failed for user eve at db.internal:5432"
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{application.ErrNotFound, 404, "not_found"},
		{application.ErrConflict, 409, "conflict"},
		{fmt.Errorf("saving: %w", application.ErrProfitLimit), 409, "profit_limit"},
		{application.Invalid("Choose one of the listed objectives."), 400, "rejected"},
		{application.Unavailable(errors.New(secret)), 503, "unavailable"},
		{errors.New(secret), 503, "unavailable"},
	} {
		for _, r := range []struct{ method, path, body string }{
			{"GET", base, ""}, {"GET", base + "/1230", ""}, {"GET", base + "/settings", ""}, {"PUT", base + "/settings", settingsPut},
			{"POST", base + "/hidden", `{"blueprint_id":1}`}, {"POST", base + "/dismissed", `{"product_id":1}`}, {"POST", base + "/1230/seen", ""},
		} {
			c := &profitFake{err: tc.err}
			w := sendProfit(t, c, r.method, r.path, id.Random{}.Hex(), r.body)
			if w.Code != tc.status || decode(t, w)["error"] != tc.code || strings.Contains(w.Body.String(), "password") || strings.Contains(w.Body.String(), "db.internal") {
				t.Errorf("%v on %s %s: %d %s", tc.err, r.method, r.path, w.Code, w.Body)
			}
		}
	}
}

func TestAWatchRefusalHasItsOwnCode(t *testing.T) {
	c := &profitFake{err: application.Invalid("That item has no manufacturing recipe in the imported data.")}
	w := sendProfit(t, c, http.MethodPost, base+"/watch", id.Random{}.Hex(), `{"product_id":1300}`)
	body := decode(t, w)
	if w.Code != 400 || body["error"] != "invalid_watch" || body["message"] != "That item has no manufacturing recipe in the imported data." {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	c = &profitFake{err: application.ErrProfitLimit}
	w = sendProfit(t, c, http.MethodPost, base+"/watch", id.Random{}.Hex(), `{"product_id":1300}`)
	if w.Code != 409 || decode(t, w)["error"] != "profit_limit" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
