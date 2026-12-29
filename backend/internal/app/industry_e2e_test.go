package app_test

// End-to-end tests of the industry module (G05 wave B, with the L01 fill-in from EVE) through the
// real composition root: the daily SDE recipe check and the hourly cost refresh from their
// schedules, consent for the two industry features at a controlled EVE SSO, the grant sync jobs,
// the fill-in service, plans held against the REAL inventory service, install once, delivery
// through the browser route, recovery of a half-made plan and the two-workspace deletion. ESI,
// the SDE host, Discord and the SSO are controlled servers. The flow tests use a manual clock; the
// deletion test uses the system clock because it signs Discord interactions with the wall time.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	indA       = 90000101
	indB       = 90000102
	indStation = 60003760
	indSystem  = 30000142

	typeTrit    = 34
	typePyerite = 35
	typeProduct = 165
)

// sdeRows is the blueprints table of the first release: one usable recipe (111 Tritanium and 7
// Pyerite per run, two products per run, 600 seconds), a reaction and a two-product recipe, both
// of which are not manufacturing recipes the module can use.
const sdeRows = `{"blueprintTypeID":681,"activities":{"manufacturing":{"time":600,"materials":[{"typeID":34,"quantity":111},{"typeID":35,"quantity":7}],"products":[{"typeID":165,"quantity":2}]}}}
{"blueprintTypeID":682,"activities":{"reaction":{"time":10,"materials":[{"typeID":1,"quantity":1}],"products":[{"typeID":2,"quantity":1}]}}}
{"blueprintTypeID":683,"activities":{"manufacturing":{"time":60,"materials":[{"typeID":34,"quantity":1}],"products":[{"typeID":9,"quantity":1},{"typeID":10,"quantity":1}]}}}
`

// sdeRowsR2 is the next release: the recipe needs 120 Tritanium per run.
const sdeRowsR2 = `{"blueprintTypeID":681,"activities":{"manufacturing":{"time":600,"materials":[{"typeID":34,"quantity":120},{"typeID":35,"quantity":7}],"products":[{"typeID":165,"quantity":2}]}}}
`

// industrySDE serves the static data export: the index of the current release and its blueprints
// table, gzip-coded.
type industrySDE struct {
	srv *httptest.Server

	mu        sync.Mutex
	release   string
	version   string
	rows      string
	downloads int
}

func newIndustrySDE(t *testing.T) *industrySDE {
	t.Helper()
	s := &industrySDE{release: "R1", version: "bp-v1", rows: sdeRows}
	mux := http.NewServeMux()
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	mux.HandleFunc("/tranquility/latest/{$}", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"release": s.release, "tables": map[string]any{
			"blueprints": map[string]any{"version": s.version, "jsonl": map[string]string{"url": s.srv.URL + "/tranquility/" + s.release + "/blueprints.jsonl"}},
		}})
	})
	mux.HandleFunc("/tranquility/{release}/blueprints.jsonl", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.downloads++
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write([]byte(s.rows))
		_ = zw.Close()
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(b.Bytes())
	})
	return s
}

func (s *industrySDE) publish(release, version, rows string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release, s.version, s.rows = release, version, rows
}

func (s *industrySDE) tableDownloads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.downloads
}

// industryESI serves what industry reads: per character the blueprints, jobs, skills and
// standings (with a bearer token) and the two public lists.
type industryESI struct {
	srv *httptest.Server

	mu   sync.Mutex
	data map[uint64]map[string]string // character -> kind -> JSON body
	auth []string
}

var industryPath = regexp.MustCompile(`^/characters/(\d+)/(blueprints|industry/jobs|skills|standings)$`)

func newIndustryESI(t *testing.T) *industryESI {
	t.Helper()
	f := &industryESI{data: map[uint64]map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *industryESI) set(character uint64, kind, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data[character] == nil {
		f.data[character] = map[string]string{}
	}
	f.data[character][kind] = body
}

func (f *industryESI) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auth...)
}

func (f *industryESI) handle(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(time.Hour).Format(http.TimeFormat))
	switch r.URL.Path {
	case "/industry/systems":
		fmt.Fprintf(w, `[{"solar_system_id":%d,"cost_indices":[{"activity":"manufacturing","cost_index":0.0357}]}]`, indSystem)
		return
	case "/markets/prices":
		fmt.Fprint(w, `[{"type_id":34,"adjusted_price":5.25},{"type_id":35,"adjusted_price":100.0}]`)
		return
	}
	m := industryPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var ch uint64
	fmt.Sscan(m[1], &ch)
	f.mu.Lock()
	defer f.mu.Unlock()
	a := r.Header.Get("Authorization")
	f.auth = append(f.auth, a)
	if !strings.HasPrefix(a, "Bearer ") || len(a) < 12 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	list, ok := f.data[ch][m[2]]
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	h.Set("X-Pages", "1")
	fmt.Fprint(w, list)
}

type indWorld struct {
	invWorld
	clk *clock.Manual // nil under the system clock
	ind *industryESI
	sde *industrySDE
}

// newIndWorld starts the app with the web, grants, inventory and every industry feed on. A manual
// clock starts at start0; with the system clock the Discord side is the interaction-signing world
// of the account tests.
func newIndWorld(t *testing.T, manual bool) *indWorld {
	t.Helper()
	e := setup(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &indWorld{ind: newIndustryESI(t), sde: newIndustrySDE(t)}
	var clk clock.Clock = clock.System{}
	if manual {
		w.clk = clock.NewManual(start0)
		clk = w.clk
	}
	sso := ssotest.New(t, clk)
	dc := newFakeDiscord(t)
	kv := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"INDUSTRY__ENABLED", "true", "INDUSTRY__SDE_RECIPES_ENABLED", "true", "INDUSTRY__COST_DATA_ENABLED", "true",
		"INDUSTRY__ESI_SYNC_ENABLED", "true", "INDUSTRY__SKILLS_ENABLED", "true",
		"WEB__SESSION_TTL_SECS", "604800", // the manual clock runs days ahead
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(pub), "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret}
	cfg := e.config(t, kv...)
	ctx, cancel := context.WithCancel(context.Background())
	opts := app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL, ESIBaseURL: w.ind.srv.URL, SDEBaseURL: w.sde.srv.URL}
	if manual {
		opts.Clock = w.clk
	}
	r, err := app.StartWith(ctx, cfg, e.logger(), opts)
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	w.invWorld = invWorld{world: world{r: r, sso: sso, dc: dc, priv: priv, log: e.log}, conn: pgtest.Connect(t, e.db)}
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES
		(34, 'Tritanium', 'tritanium', 1, 10000, 4), (35, 'Pyerite', 'pyerite', 1, 10000, 4), (165, 'Rifter', 'rifter', 1, 27289000000, 6)`)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002)`, indStation)
	return w
}

// grant plays the whole consent for the industry features and returns the grant id.
func (w *indWorld) grant(t *testing.T, u user) string {
	t.Helper()
	status, raw := w.send(t, "POST", "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["industry","industry_skills"]}`, u.pilot.Character), u)
	var started struct {
		URL string `json:"authorize_url"`
	}
	if status != 200 || json.Unmarshal([]byte(raw), &started) != nil || started.URL == "" {
		t.Fatalf("consent start: %d %s", status, raw)
	}
	back := w.atSSO(t, started.URL, u.pilot)
	done := w.do(t, "GET", back, nil, u.session)
	text := body(t, done)
	if done.StatusCode >= 400 {
		t.Fatalf("consent callback: %d %s", done.StatusCode, text)
	}
	var grant string
	if err := w.conn.QueryRow(context.Background(), `SELECT grant_id FROM grants_grants WHERE character_id = $1`, int64(u.pilot.Character)).Scan(&grant); err != nil {
		t.Fatalf("no grant after consent: %v", err)
	}
	return grant
}

func (w *indWorld) scheduled(t *testing.T, source string, every time.Duration) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE $1 AND job_type = 'grants.sync' AND interval_ms = $2 AND enabled = 1`,
		"grants-sync:%:"+source, int64(every/time.Millisecond))
}

// addStock puts manual stock at the station through the real route.
func (w *indWorld) addStock(t *testing.T, u user, typ uint32, qty uint64) {
	t.Helper()
	status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":%d}`, indStation, typ, qty), u)
	if status != 200 {
		t.Fatalf("add manual stock: %d %s", status, raw)
	}
}

func (w *indWorld) workspaceOf(t *testing.T, u user) id.Workspace {
	t.Helper()
	ws, err := id.ParseWorkspace(u.workspace)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// available is what the real inventory service says is free to hold.
func (w *indWorld) available(t *testing.T, ws id.Workspace, typ id.Type) uint64 {
	t.Helper()
	g := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: indStation, TypeID: typ}
	a, err := w.r.Stock().Inventory.Available(context.Background(), authority.Mint(ws), g)
	if err != nil {
		t.Fatalf("available %d: %v", typ, err)
	}
	return a.Available
}

type indOverview struct {
	PlansEnabled bool `json:"plans_enabled"`
	Blueprints   []struct {
		ID            string  `json:"id"`
		Kind          string  `json:"kind"`
		RunsRemaining *string `json:"runs_remaining"`
		CommittedRuns string  `json:"committed_runs"`
		ME            int     `json:"me_level"`
		Owner         *string `json:"owner_character_id"`
		RecipeVersion string  `json:"recipe_version"`
	} `json:"blueprints"`
	Plans []struct {
		ID              string  `json:"id"`
		Status          string  `json:"status"`
		DeliveredOutput *string `json:"delivered_output"`
		InstallFee      *string `json:"install_fee"`
		ExpectedOutput  string  `json:"expected_output"`
		Inputs          []struct {
			TypeID          uint32 `json:"type_id"`
			Quantity        string `json:"quantity"`
			ReservationHeld bool   `json:"reservation_held"`
		} `json:"inputs"`
	} `json:"plans"`
}

func (w *indWorld) overview(t *testing.T, u user) indOverview {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/industry", nil, u.session)
	raw := body(t, resp)
	var o indOverview
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &o) != nil {
		t.Fatalf("industry overview: %d %s", resp.StatusCode, raw)
	}
	return o
}

func TestIndustryFillsFromEveAndPlansHoldRealStockThroughDelivery(t *testing.T) {
	w := newIndWorld(t, true)
	ctx := context.Background()
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}

	// The schedules of the two feeds exist after start and run without any pilot: the recipes of
	// release R1 and the cost data are loaded.
	for _, key := range []string{"industry-recipe-check", "industry-cost-refresh"} {
		if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = $1 AND enabled = 1`, key); n != 1 {
			t.Fatalf("schedule %s exists %d times, want 1", key, n)
		}
	}
	w.waitFor(t, "the recipes of release R1", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM industry_sde_state WHERE release_id = 'R1' AND table_version = 'bp-v1'`) == 1
	})
	w.waitFor(t, "the cost data", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM industry_cost_indices`) == 1 && w.count(t, `SELECT COUNT(*) FROM industry_adjusted_prices`) == 2
	})
	if n := w.count(t, `SELECT COUNT(*) FROM industry_sde_recipes`); n != 1 {
		t.Fatalf("%d recipes loaded; the reaction and the two-product recipe are not manufacturing recipes the module can use", n)
	}
	if got := w.sde.tableDownloads(); got != 1 {
		t.Fatalf("the table was downloaded %d times", got)
	}

	a := w.signIn(t, pilot(indA, "Alpha"))
	b := w.signIn(t, pilot(indB, "Bravo"))
	wsA, wsB := w.workspaceOf(t, a), w.workspaceOf(t, b)

	// Alpha has an original (ME 10, TE 20) and a copy with two runs left (ME 4, TE 8), skills and
	// one standing. Bravo has nothing and never consents.
	w.ind.set(indA, "blueprints", `[
 {"item_id":1,"type_id":681,"location_id":60003760,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":10,"time_efficiency":20},
 {"item_id":2,"type_id":681,"location_id":60003760,"location_flag":"Hangar","quantity":-2,"runs":2,"material_efficiency":4,"time_efficiency":8}]`)
	w.ind.set(indA, "industry/jobs", `[]`)
	w.ind.set(indA, "skills", `{"skills":[{"skill_id":3380,"active_skill_level":5,"trained_skill_level":5,"skillpoints_in_skill":1},{"skill_id":3388,"active_skill_level":2,"trained_skill_level":2,"skillpoints_in_skill":1}],"total_sp":2}`)
	w.ind.set(indA, "standings", `[{"from_id":500001,"from_type":"faction","standing":5.5}]`)

	w.grant(t, a)
	if n := w.scheduled(t, "industry", 30*time.Minute); n != 1 {
		t.Fatalf("the consent wrote %d industry sync schedules, want 1", n)
	}
	if n := w.scheduled(t, "industry_skills", 6*time.Hour); n != 1 {
		t.Fatalf("the consent wrote %d skills sync schedules, want 1", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM industry_character_blueprints WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d blueprints are known before any sync", n)
	}

	w.clk.Advance(33 * time.Minute) // the 30 minute interval plus at most a tenth of spread
	w.waitFor(t, "the blueprints sync", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2`, a.workspace, int64(indA)) == 2
	})
	w.clk.Advance(7 * time.Hour) // the 6 hour interval plus a tenth
	w.waitFor(t, "the skills sync", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2`, a.workspace, int64(indA)) == 2
	})

	fill := w.r.IndustryFill()
	svc := w.r.Industry()
	chA := id.NewCharacter(indA)

	// Observations belong to the character and its workspace: Bravo sees none of them.
	if obs, err := fill.ObservedBlueprints(ctx, wsB, chA); err != nil || len(obs.Blueprints) != 0 {
		t.Fatalf("another workspace sees %d observed blueprints: %v", len(obs.Blueprints), err)
	}
	if _, err := fill.Prefill(ctx, wsB, industry.PrefillRequest{Character: chA, ItemID: 1, Runs: 3}); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("another workspace prefilled Alpha's blueprint: %v", err)
	}
	obs, err := fill.ObservedBlueprints(ctx, wsA, chA)
	if err != nil || len(obs.Blueprints) != 2 {
		t.Fatalf("alpha observed %+v: %v", obs, err)
	}

	// Two facility profiles: a plain station with 2 % tax, and one with a 2 % material rig.
	home := industry.FacilityProfile{Name: "Home", SystemID: indSystem, FacilityTaxBP: 200}
	rigged := industry.FacilityProfile{Name: "Rigged", SystemID: indSystem, FacilityTaxBP: 200, MaterialModifiersBP: []uint32{200}}
	for _, p := range []industry.FacilityProfile{home, rigged} {
		if err := fill.SaveProfile(ctx, wsA, p); err != nil {
			t.Fatal(err)
		}
	}

	// Prefill for 3 runs of the original, ME 10. Hand-computed:
	//   Tritanium 3 x 111 x 0.90 = 299.7 -> 300      Pyerite 3 x 7 x 0.90 = 18.9 -> 19
	//   EIV = 3 x (111 x 5.25 + 7 x 100.00) = 3 x 1282.75 = 3848.25
	//   install = 3848.25 x (0.0357 + 0.02) = 214.347525 -> 214.35
	//   time = 3 x 600 x 0.60 (TE 20, 2 % a level) x 0.80 (Industry V, 4 %) x 0.94 (Advanced Industry II, 3 %)
	//        = 812.16 -> 812 s
	draft, err := fill.Prefill(ctx, wsA, industry.PrefillRequest{Character: chA, ItemID: 1, Runs: 3, Profile: "Home"})
	if err != nil {
		t.Fatal(err)
	}
	if draft.RecipeVersion != "sde:R1" || draft.ME != 10 || draft.TE != 20 || draft.ProductType != typeProduct {
		t.Fatalf("draft %+v", draft)
	}
	if len(draft.Materials) != 2 || draft.Materials[0] != (industry.Material{Type: typeTrit, Base: 300}) || draft.Materials[1] != (industry.Material{Type: typePyerite, Base: 19}) {
		t.Fatalf("material quantities %+v, want 300 and 19 (rounded up once, after ME)", draft.Materials)
	}
	if len(draft.EIV.Reasons) != 0 || draft.EIV.Value.String() != "3848.25" {
		t.Fatalf("EIV %+v, want 3848.25", draft.EIV)
	}
	if len(draft.InstallCost.Reasons) != 0 || draft.InstallCost.Value.String() != "214.35" {
		t.Fatalf("install cost %+v, want 214.35", draft.InstallCost)
	}
	if len(draft.JobSeconds.Reasons) != 0 || draft.JobSeconds.Value != 812 {
		t.Fatalf("job time %+v, want 812", draft.JobSeconds)
	}
	if draft.Formula != industry.NotYetChecked || draft.Label != industry.FormulaUncheckedLabel {
		t.Fatalf("the unchecked formula is not labeled: %+v", draft)
	}
	// An override of the facility changes the quantities by the rule, not by guesswork:
	// 3 x 111 x 0.90 x 0.98 = 293.706 -> 294 and 3 x 7 x 0.90 x 0.98 = 18.522 -> 19.
	rig, err := fill.Prefill(ctx, wsA, industry.PrefillRequest{Character: chA, ItemID: 1, Runs: 3, Profile: "Rigged"})
	if err != nil {
		t.Fatal(err)
	}
	if rig.Materials[0].Base != 294 || rig.Materials[1].Base != 19 {
		t.Fatalf("with the rig: %+v", rig.Materials)
	}
	// Without a profile the figures that need a facility are unknown, never zero.
	bare, err := fill.Prefill(ctx, wsA, industry.PrefillRequest{Character: chA, ItemID: 1, Runs: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(bare.InstallCost.Reasons) == 0 || bare.Materials[0].Base != 300 {
		t.Fatalf("bare draft %+v", bare)
	}

	// Stock: plenty of Tritanium, little Pyerite.
	w.addStock(t, a, typeTrit, 100000)
	w.addStock(t, a, typePyerite, 30)

	// Adopt both blueprints with their SDE recipe.
	bpo, err := fill.AdoptBlueprint(ctx, wsA, chA, 1)
	if err != nil {
		t.Fatal(err)
	}
	bpc, err := fill.AdoptBlueprint(ctx, wsA, chA, 2)
	if err != nil {
		t.Fatal(err)
	}
	if bpo.RecipeVersion != "sde:R1" || bpc.RunsRemaining == nil || *bpc.RunsRemaining != 2 {
		t.Fatalf("adopted %+v %+v", bpo, bpc)
	}
	if again, err := fill.AdoptBlueprint(ctx, wsA, chA, 1); err != nil || again.ID != bpo.ID {
		t.Fatalf("adopting twice: %+v %v", again, err)
	}

	// Plan 1: the original, 3 runs. The real inventory holds 300 and 19.
	fee := draft.InstallCost.Value
	plan1, err := svc.CreatePlan(ctx, wsA, industry.NewPlan{BlueprintID: bpo.ID, Name: "Rifters", Runs: 3, InstallFee: &fee,
		Source: inventory.ManualSource(), LocationID: indStation})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.available(t, wsA, typeTrit); got != 100000-300 {
		t.Fatalf("Tritanium free after plan 1 = %d", got)
	}
	if got := w.available(t, wsA, typePyerite); got != 30-19 {
		t.Fatalf("Pyerite free after plan 1 = %d", got)
	}

	// Blueprint limits: the copy has two runs, so three are refused, and two cannot be held yet:
	// 2 x 111 x 0.96 = 213.12 -> 214 Tritanium (there) and 2 x 7 x 0.96 = 13.44 -> 14 Pyerite
	// (only 11 are free). Nothing is held for the Tritanium either.
	holds := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace)
	_, err = svc.CreatePlan(ctx, wsA, industry.NewPlan{BlueprintID: bpc.ID, Name: "Too many", Runs: 3, Source: inventory.ManualSource(), LocationID: indStation})
	var invalid *industry.InvalidError
	if !errors.As(err, &invalid) {
		t.Fatalf("three runs on a two-run copy: %v", err)
	}
	_, err = svc.CreatePlan(ctx, wsA, industry.NewPlan{BlueprintID: bpc.ID, Name: "Short", Runs: 2, Source: inventory.ManualSource(), LocationID: indStation})
	var short *industry.ShortfallError
	if !errors.As(err, &short) || len(short.Lines) != 1 || short.Lines[0] != (industry.ShortfallLine{Type: typePyerite, Needed: 14, Available: 11}) {
		t.Fatalf("a plan short of Pyerite: %v", err)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); got != holds {
		t.Fatalf("a refused plan left %d holds behind", got-holds)
	}
	if got := w.available(t, wsA, typeTrit); got != 100000-300 {
		t.Fatalf("Tritanium free after the refused plan = %d", got)
	}

	// Cancelling plan 1 gives everything back; plan 2 on the copy then fits.
	if _, err := svc.Cancel(ctx, wsA, plan1.ID); err != nil {
		t.Fatal(err)
	}
	if got := w.available(t, wsA, typeTrit); got != 100000 {
		t.Fatalf("Tritanium free after the cancel = %d", got)
	}
	if got := w.available(t, wsA, typePyerite); got != 30 {
		t.Fatalf("Pyerite free after the cancel = %d", got)
	}
	plan2, err := svc.CreatePlan(ctx, wsA, industry.NewPlan{BlueprintID: bpc.ID, Name: "Copy run", Runs: 2, Source: inventory.ManualSource(), LocationID: indStation})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.available(t, wsA, typeTrit); got != 100000-214 {
		t.Fatalf("Tritanium free after plan 2 = %d", got)
	}
	// The plan is reserved, so the route shows it with its holds.
	o := w.overview(t, a)
	if len(o.Plans) != 2 || !o.PlansEnabled {
		t.Fatalf("overview %+v", o)
	}
	for _, p := range o.Plans {
		if p.ID == plan2.ID && (p.Status != "reserved" || len(p.Inputs) != 2 || !p.Inputs[0].ReservationHeld) {
			t.Fatalf("plan 2 in the overview: %+v", p)
		}
	}

	// Install once: the inputs are consumed, and a second install, with the old version or the new
	// one, changes nothing.
	endsAt := w.clk.Now().Plus(time.Hour)
	installed, err := svc.Install(ctx, wsA, plan2.ID, plan2.Version, endsAt)
	if err != nil || installed.Status != industry.Running {
		t.Fatalf("install: %+v %v", installed, err)
	}
	for _, version := range []uint64{plan2.Version, installed.Version} {
		if _, err := svc.Install(ctx, wsA, plan2.ID, version, endsAt.Plus(time.Hour)); !errors.Is(err, industry.ErrConflict) {
			t.Fatalf("a second install with version %d: %v", version, err)
		}
	}
	if got := w.available(t, wsA, typeTrit); got != 100000-214 {
		t.Fatalf("consumed stock came back or was taken twice: %d", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1 AND state = 'consumed'`, a.workspace); n != 2 {
		t.Fatalf("%d consumed holds, want 2", n)
	}
	// A running job cannot be delivered.
	post := func(path, payload string) (int, string) { return w.send(t, "POST", path, payload, a) }
	deliverPath := "/api/v1/industry/plans/" + plan2.ID + "/deliver"
	if status, raw := post(deliverPath, `{"quantity":4}`); status != 400 || !strings.Contains(raw, "not finished") {
		t.Fatalf("delivering a running job: %d %s", status, raw)
	}

	// The job ends: the output is not stock, and delivery is what records it.
	w.clk.Advance(2 * time.Hour)
	o = w.overview(t, a)
	var finished bool
	for _, p := range o.Plans {
		if p.ID == plan2.ID {
			finished = p.Status == "finished" && p.DeliveredOutput == nil && p.ExpectedOutput == "4"
		}
	}
	if !finished {
		t.Fatalf("a job past its end time: %+v", o.Plans)
	}
	if got := w.available(t, wsA, typeProduct); got != 0 {
		t.Fatalf("output counted as stock before delivery: %d", got)
	}
	// Bravo cannot deliver Alpha's plan.
	if status, _ := w.send(t, "POST", deliverPath, `{"quantity":4}`, b); status != 404 {
		t.Fatalf("another workspace delivered: %d", status)
	}
	if status, raw := post(deliverPath, `{"quantity":5}`); status != 400 || !strings.Contains(raw, "rejected") {
		t.Fatalf("delivering more than planned: %d %s", status, raw)
	}
	if status, raw := post(deliverPath, `{"quantity":4,"x":1}`); status != 400 || !strings.Contains(raw, "bad_request") {
		t.Fatalf("an unknown field: %d %s", status, raw)
	}
	status, raw := post(deliverPath, `{"quantity":4}`)
	if status != 200 || !strings.Contains(raw, `"status":"delivered"`) || !strings.Contains(raw, `"delivered_output":"4"`) {
		t.Fatalf("delivery: %d %s", status, raw)
	}
	if status, _ := post(deliverPath, `{"quantity":4}`); status != 409 {
		t.Fatalf("delivering twice: %d", status)
	}

	// A new SDE release: the daily check sees the changed table and loads it. The recipe a
	// blueprint was adopted with keeps its version; a new prefill uses the new one.
	w.sde.publish("R2", "bp-v2", sdeRowsR2)
	w.clk.Advance(25 * time.Hour)
	w.waitFor(t, "the recipes of release R2", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM industry_sde_state WHERE release_id = 'R2' AND table_version = 'bp-v2'`) == 1
	})
	if got := w.sde.tableDownloads(); got != 2 {
		t.Fatalf("the table was downloaded %d times after one change", got)
	}
	next, err := fill.Prefill(ctx, wsA, industry.PrefillRequest{Character: chA, ItemID: 1, Runs: 3, Profile: "Home"})
	if err != nil || next.RecipeVersion != "sde:R2" || next.Materials[0].Base != 324 { // 3 x 120 x 0.90
		t.Fatalf("prefill after R2: %+v %v", next, err)
	}
	o = w.overview(t, a)
	for _, bp := range o.Blueprints {
		if bp.RecipeVersion != "sde:R1" {
			t.Fatalf("an adopted blueprint changed its recipe version to %q", bp.RecipeVersion)
		}
	}
	// Another day without a change downloads nothing more.
	checks := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'IndustryRecipeCheck' AND status = 'succeeded'`)
	w.clk.Advance(25 * time.Hour)
	w.waitFor(t, "another recipe check", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'IndustryRecipeCheck' AND status = 'succeeded'`) > checks
	})
	if got := w.sde.tableDownloads(); got != 2 {
		t.Fatalf("an unchanged table was downloaded again: %d", got)
	}

	// Tokens reached ESI as bearers and never the log.
	if len(w.ind.tokens()) == 0 {
		t.Fatal("no authenticated request reached ESI")
	}
	for _, auth := range w.ind.tokens() {
		if tok := strings.TrimPrefix(auth, "Bearer "); len(tok) < 8 || strings.Contains(w.log.String(), tok) {
			t.Fatalf("an ESI token is missing or leaked into the log (%d chars)", len(tok))
		}
	}

	// Every envelope the flow wrote matches its contract.
	rows, err := w.conn.Query(ctx, `SELECT event_type, envelope FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var event, env string
		if err := rows.Scan(&event, &env); err != nil {
			t.Fatal(err)
		}
		var head struct {
			Type string `json:"job_type"`
		}
		if err := json.Unmarshal([]byte(env), &head); err != nil {
			t.Fatalf("%s envelope is not JSON: %v", event, err)
		}
		seen[head.Type]++
		if err := reg.Validate([]byte(env)); err != nil {
			t.Errorf("%s envelope breaks its contract: %v\n%s", head.Type, err, env)
		}
	}
	for _, typ := range []string{"grants.sync", "IndustryRecipeCheck", "IndustryCostRefresh"} {
		if seen[typ] == 0 {
			t.Errorf("the flow wrote no %s envelope, so its contract was not checked", typ)
		}
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
}

func TestAHalfMadePlanIsSettledAtRecoveryAndReleasesItsRealHolds(t *testing.T) {
	w := newIndWorld(t, true)
	ctx := context.Background()
	a := w.signIn(t, pilot(indA, "Alpha"))
	ws := w.workspaceOf(t, a)
	w.addStock(t, a, typeTrit, 1000)
	w.addStock(t, a, typePyerite, 5)
	svc := w.r.Industry()

	bp, err := svc.AddBlueprint(ctx, ws, industry.NewBlueprint{BlueprintType: 681, ProductType: typeProduct, ProductPerRun: 2, Kind: industry.Original,
		RecipeVersion: "typed", Materials: []industry.Material{{Type: typeTrit, Base: 100}, {Type: typePyerite, Base: 2}}})
	if err != nil {
		t.Fatal(err)
	}

	// A creation that died after the first hold: the plan is pending, Tritanium is held in the real
	// inventory under the plan's key and Pyerite is not.
	plan := strings.Repeat("a", 32)
	now := int64(w.clk.Now())
	w.sql(t, `INSERT INTO industry_plans (plan_id, workspace_id, blueprint_id, name, runs, modifiers_bp, source_kind, location_id, state, version, created_at, updated_at)
		VALUES ($1, $2, $3, 'Half made', 1, '', 'manual', $4, 'pending', 1, $5, $5)`, plan, a.workspace, bp.ID, int64(indStation), now)
	w.sql(t, `INSERT INTO industry_plan_inputs (plan_id, workspace_id, type_id, quantity) VALUES ($1, $2, 34, 100), ($1, $2, 35, 2)`, plan, a.workspace)
	g := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: indStation, TypeID: typeTrit}
	if _, err := w.r.Stock().Inventory.Reserve(ctx, authority.Mint(ws), inventory.ReserveRequest{
		IdempotencyKey: "industry:" + plan + ":34", OwnerRef: "industry:" + plan, Group: g, Quantity: 100}); err != nil {
		t.Fatal(err)
	}
	if got := w.available(t, ws, typeTrit); got != 900 {
		t.Fatalf("Tritanium free with the half-made hold = %d", got)
	}

	// Too young to be abandoned: the creation may still be running, so recovery leaves it.
	if n, err := svc.Recover(ctx); err != nil || n != 0 {
		t.Fatalf("recovery of a fresh pending plan: %d %v", n, err)
	}
	if got := w.available(t, ws, typeTrit); got != 900 {
		t.Fatalf("a fresh pending plan lost its hold: %d", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM industry_plans WHERE plan_id = $1`, plan); n != 1 {
		t.Fatal("a fresh pending plan was removed")
	}

	// After ten minutes it is abandoned: the held units come back, nothing is left held for
	// Pyerite, and the plan is gone, so the blueprint is free again.
	w.clk.Advance(11 * time.Minute)
	if n, err := svc.Recover(ctx); err != nil || n != 1 {
		t.Fatalf("recovery: %d %v", n, err)
	}
	if got := w.available(t, ws, typeTrit); got != 1000 {
		t.Fatalf("Tritanium free after recovery = %d", got)
	}
	if got := w.available(t, ws, typePyerite); got != 5 {
		t.Fatalf("Pyerite free after recovery = %d", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM industry_plans WHERE plan_id = $1`, plan); n != 0 {
		t.Fatal("the abandoned plan is still stored")
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1 AND state = 'active'`, a.workspace); n != 0 {
		t.Fatalf("%d holds are still active", n)
	}
	if _, err := svc.CreatePlan(ctx, ws, industry.NewPlan{BlueprintID: bp.ID, Name: "Again", Runs: 1, Source: inventory.ManualSource(), LocationID: indStation}); err != nil {
		t.Fatalf("the blueprint is not free after recovery: %v", err)
	}
	// A repeat finds nothing to do.
	if n, err := svc.Recover(ctx); err != nil || n != 0 {
		t.Fatalf("a second recovery: %d %v", n, err)
	}
}

// industryTables are the tables that hold a workspace's industry data.
var industryTables = []string{"industry_blueprints", "industry_plans", "industry_plan_inputs", "industry_character_blueprints",
	"industry_character_jobs", "industry_character_skills", "industry_character_standings", "industry_observation_state",
	"industry_facility_profiles", "industry_job_claims"}

// syncNow writes the outbox row a grants scheduler would write for one source, which a system-clock
// test cannot wait for.
func (w *indWorld) syncNow(t *testing.T, grant, source string, n int) {
	t.Helper()
	var gen int64
	if err := w.conn.QueryRow(context.Background(), `SELECT generation FROM grants_grants WHERE grant_id = $1`, grant).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	now := int64(w.now())
	env := map[string]any{
		"job_id": fmt.Sprintf("00000000-0000-4000-8000-%012d", n), "job_type": "grants.sync", "schema_version": 1,
		"created_at": now, "scheduled_for": now, "correlation_id": fmt.Sprintf("11111111-0000-4000-8000-%012d", n),
		"idempotency_key": fmt.Sprintf("e2e-industry-sync-%d", n),
		"payload":         map[string]any{"grant_id": grant, "source": source, "expected_generation": gen},
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, 'grants.sync', 'auth-refresh', $2, $3, 'pending', $4, $4)`, env["job_id"], string(raw), env["idempotency_key"], now)
}

func (w *indWorld) now() clock.Millis {
	if w.clk != nil {
		return w.clk.Now()
	}
	return clock.System{}.Now()
}

func TestErasingOneAccountRemovesOnlyItsIndustryDataAndADisconnectRemovesTheObservations(t *testing.T) {
	w := newIndWorld(t, false)
	ctx := context.Background()
	for _, ch := range []uint64{indA, indB} {
		w.ind.set(ch, "blueprints", `[{"item_id":1,"type_id":681,"location_id":60003760,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":10,"time_efficiency":20}]`)
		w.ind.set(ch, "industry/jobs", `[]`)
		w.ind.set(ch, "skills", `{"skills":[{"skill_id":3380,"active_skill_level":5,"trained_skill_level":5,"skillpoints_in_skill":1}],"total_sp":1}`)
		w.ind.set(ch, "standings", `[{"from_id":500001,"from_type":"faction","standing":1.0}]`)
	}
	w.waitFor(t, "the recipes", func() bool { return w.count(t, `SELECT COUNT(*) FROM industry_sde_recipes`) == 1 })

	// Alpha is linked to Discord user 1001 first, then signs in with the browser: one workspace.
	if page := w.discordLink(t, "1001", pilot(indA, "Alpha")); !strings.Contains(page, "Alpha") {
		t.Fatalf("link page: %q", page)
	}
	a := w.signIn(t, pilot(indA, "Alpha"))
	b := w.signIn(t, pilot(indB, "Bravo"))
	if a.workspace == b.workspace {
		t.Fatal("two pilots share a workspace")
	}
	n := 0
	for _, u := range []user{a, b} {
		grant := w.grant(t, u)
		for _, source := range []string{"industry", "industry_skills"} {
			n++
			w.syncNow(t, grant, source, n)
		}
		ws := w.workspaceOf(t, u)
		w.waitFor(t, "both syncs", func() bool {
			return w.count(t, `SELECT COUNT(*) FROM industry_character_blueprints WHERE workspace_id = $1`, u.workspace) == 1 &&
				w.count(t, `SELECT COUNT(*) FROM industry_character_skills WHERE workspace_id = $1`, u.workspace) == 1
		})
		w.addStock(t, u, typeTrit, 5000)
		w.addStock(t, u, typePyerite, 100)
		fill, svc := w.r.IndustryFill(), w.r.Industry()
		ch := id.NewCharacter(u.pilot.Character)
		if err := fill.SaveProfile(ctx, ws, industry.FacilityProfile{Name: "Home", SystemID: indSystem, FacilityTaxBP: 200}); err != nil {
			t.Fatal(err)
		}
		bp, err := fill.AdoptBlueprint(ctx, ws, ch, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CreatePlan(ctx, ws, industry.NewPlan{BlueprintID: bp.ID, Name: "Run", Runs: 2, Source: inventory.ManualSource(), LocationID: indStation}); err != nil {
			t.Fatal(err)
		}
	}
	rowsOf := func(ws string) map[string]int {
		out := map[string]int{}
		for _, table := range industryTables {
			out[table] = w.count(t, `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, ws)
		}
		return out
	}
	before := rowsOf(b.workspace)
	for _, table := range industryTables {
		if rowsOf(a.workspace)[table] == 0 && table != "industry_job_claims" && table != "industry_character_jobs" && table != "industry_character_standings" {
			t.Fatalf("setup: alpha has no rows in %s", table)
		}
	}
	if o := w.overview(t, a); len(o.Plans) != 1 || len(o.Blueprints) != 1 {
		t.Fatalf("alpha's overview: %+v", o)
	}

	// Alpha deletes the account in Discord.
	yes, _ := w.ask(t, "1001", "eve-delete-account")
	if text := w.press(t, "1001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	for table, count := range rowsOf(a.workspace) {
		if count != 0 {
			t.Errorf("%s still holds %d rows of the deleted workspace", table, count)
		}
	}
	after := rowsOf(b.workspace)
	for table, count := range before {
		if after[table] != count {
			t.Errorf("%s: bravo had %d rows before alpha's deletion and %d after", table, count, after[table])
		}
	}
	if o := w.overview(t, b); len(o.Plans) != 1 || len(o.Blueprints) != 1 {
		t.Fatalf("bravo's overview after alpha's deletion: %+v", o)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM industry_sde_recipes`); n != 1 {
		t.Fatalf("the shared recipes were removed with an account: %d", n)
	}

	// Bravo disconnects the character: what ESI told about it goes, the pilot's own plans stay.
	var grants struct {
		Grants []struct {
			ID string `json:"id"`
		} `json:"grants"`
	}
	if err := json.Unmarshal([]byte(body(t, w.do(t, "GET", "/api/v1/grants", nil, b.session))), &grants); err != nil || len(grants.Grants) != 1 {
		t.Fatalf("grants of bravo: %+v %v", grants, err)
	}
	if status, raw := w.send(t, "DELETE", "/api/v1/grants/"+grants.Grants[0].ID, "", b); status != 204 {
		t.Fatalf("disconnect: %d %s", status, raw)
	}
	for _, table := range []string{"industry_character_blueprints", "industry_character_jobs", "industry_character_skills", "industry_character_standings", "industry_observation_state"} {
		if n := w.count(t, `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, b.workspace); n != 0 {
			t.Errorf("%s still holds %d observations after the disconnect", table, n)
		}
	}
}
