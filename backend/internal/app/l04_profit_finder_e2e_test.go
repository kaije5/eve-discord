package app_test

// L04 T10: the profit finder acceptance scenario "what pays best" (design section 7) over the real
// modules: planning, industry, inventory, finance and market data, with real PostgreSQL and Redis,
// a manual clock and a fake ESI that serves the hub order books. Everything goes through the HTTP
// routes (the session, the token and the contract file check every answer). The data is invented:
// type ids, blueprints, prices, skills and stock have the shape of a real pilot's, not its numbers.
//
// One hub (Jita). Batch of 2 runs. The pilot has two characters: Alpha (Industry 4, Accounting 3,
// Broker Relations 4) and a second one with no skill levels at all.
//
//	A  920001  Alpha  5 per run, 3600 s   per run: 100 Tritanium, 10 Pyerite   the best row
//	F  920006  second 1 per run, 7200 s   per run: 50 Tritanium                ranks second, its owner's fees
//	B  920002  Alpha  material with no price (a market with no sell orders)   can't tell yet
//	C  920003  Alpha  the bid ladder absorbs 6 of 10 units                    partial
//	D  920004  Alpha  its product market stops answering                      stale, then ranked again
//	E  920005  Alpha  sells for less than it costs                            loses ISK
//	W  920007  watched, blueprint not owned                                   what-if row

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

const (
	prodA = 920001
	prodB = 920002
	prodC = 920003
	prodD = 920004
	prodE = 920005
	prodF = 920006
	prodW = 920007

	bpA = 820001
	bpB = 820002
	bpC = 820003
	bpD = 820004
	bpE = 820005
	bpF = 820006
	bpW = 820007

	matNoPrice = 920101 // a material nobody sells in the hub

	accountingSkill = 16622
	brokerSkill     = 3446
	industrySkill   = 3380

	secondChar = 90009002
)

// typeDown makes the order book of chosen types answer 503, so that one row's price ages while the
// others are collected again.
type typeDown struct {
	inner http.Handler
	mu    sync.Mutex
	down  map[string]bool
}

func (d *typeDown) set(typ int, down bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.down[fmt.Sprint(typ)] = down
}

func (d *typeDown) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	dead := d.down[r.URL.Query().Get("type_id")]
	d.mu.Unlock()
	if dead && strings.Contains(r.URL.Path, "/orders") {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	d.inner.ServeHTTP(w, r)
}

type profitWorld struct {
	*buildWorld
	down *typeDown
}

func newProfitWorld(t *testing.T, manual bool) *profitWorld {
	t.Helper()
	w := &profitWorld{buildWorld: newBuildWorld(t, manual, "FINANCE__ENABLED", "true")}
	w.down = &typeDown{inner: w.ladders, down: map[string]bool{}}
	w.esi.serveMarkets(w.down)
	return w
}

// recipe stores a manufacturing recipe of the static data and the market type of its product.
func (w *profitWorld) recipe(t *testing.T, bp, product, perRun, seconds int, materials ...[2]int) {
	t.Helper()
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES ($1, $2, $3, 1, 10000, 6)
ON CONFLICT (type_id) DO NOTHING`, product, fmt.Sprintf("Product %d", product), fmt.Sprintf("product %d", product))
	w.sql(t, `INSERT INTO industry_sde_recipes (blueprint_type_id, product_type_id, product_per_run, time_seconds) VALUES ($1, $2, $3, $4)`, bp, product, perRun, seconds)
	for _, m := range materials {
		w.sql(t, `INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity) VALUES ($1, $2, $3)`, bp, m[0], m[1])
	}
}

// owned gives a character an original blueprint as ESI lists it.
func (w *profitWorld) owned(t *testing.T, u user, character uint64, item, bp, me, te int) {
	t.Helper()
	w.sql(t, `INSERT INTO industry_character_blueprints (workspace_id, character_id, item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level)
VALUES ($1, $2, $3, $4, $5, 'Hangar', -1, -1, $6, $7)`, u.workspace, character, item, bp, planHome, me, te)
}

// skills stores a character's skill list as a sync just read it.
func (w *profitWorld) skills(t *testing.T, u user, character uint64, levels map[int]int) {
	t.Helper()
	for skill, level := range levels {
		w.sql(t, `INSERT INTO industry_character_skills (workspace_id, character_id, skill_id, level) VALUES ($1, $2, $3, $4)`, u.workspace, character, skill, level)
	}
	w.synced(t, u, character)
}

// synced marks the character's lists as read now, which the manual clock must be moved past the
// limit to undo.
func (w *profitWorld) synced(t *testing.T, u user, character uint64) {
	t.Helper()
	for _, src := range []string{"blueprints", "skills"} {
		w.sql(t, `INSERT INTO industry_observation_state (workspace_id, character_id, source, observed_at, synced_at, row_count) VALUES ($1, $2, $3, $4, $4, 1)
ON CONFLICT (workspace_id, character_id, source) DO UPDATE SET observed_at = $4, synced_at = $4`, u.workspace, character, src, int64(w.now()))
	}
	w.sql(t, `UPDATE industry_cost_state SET indices_observed_at = $1, prices_observed_at = $1, loaded_at = $1`, int64(w.now()))
}

func (w *profitWorld) settings(t *testing.T, u user, version int, extra string) {
	t.Helper()
	body := fmt.Sprintf(`{"objective":"profit_per_hour","basis":"instant","batch_runs":2,"hubs":["%d"],"valuation_hub":"%d","build":{"source":"manual","location_id":"%d"},`+
		`"facility_profile":"Home","min_margin_bp":null,"exposure_cap":null%s,"version":%d}`, jita, jita, planHome, extra, version)
	w.expect(t, 200, "PUT", profit+"/settings", body, u)
}

func (w *profitWorld) raw(t *testing.T, path string, u user) string {
	t.Helper()
	return w.expect(t, 200, "GET", path, "", u)
}

// ---- wire forms of the parts of the answers this scenario reads

type pfig struct {
	State   string   `json:"state"`
	Total   *string  `json:"total"`
	Fresh   bool     `json:"fresh"`
	Reasons []string `json:"reasons"`
}

type psig struct {
	State   string   `json:"state"`
	Amount  *string  `json:"amount"`
	Fresh   bool     `json:"fresh"`
	Reasons []string `json:"reasons"`
}

type pmetric struct {
	Value  *string `json:"value"`
	Reason *string `json:"reason"`
}

type psale struct {
	Gross pfig `json:"gross"`
	Fees  pfig `json:"fees"`
	Net   psig `json:"net"`
}

type pfull struct {
	ProductID    uint32   `json:"product_id"`
	Group        string   `json:"group"`
	Reasons      []string `json:"reasons"`
	Quality      string   `json:"quality"`
	Formula      string   `json:"formula"`
	Label        string   `json:"label"`
	Watched      bool     `json:"watched"`
	Owned        bool     `json:"owned"`
	CanBuild     bool     `json:"can_build"`
	BlueprintID  *uint32  `json:"blueprint_id"`
	CharacterID  *string  `json:"character_id"`
	BorrowedFrom *string  `json:"borrowed_from_character_id"`
	ME           uint8    `json:"me"`
	Runs         string   `json:"runs"`
	Units        string   `json:"units"`
	Absorbed     string   `json:"absorbed"`
	Seconds      *string  `json:"seconds"`
	Materials    pfig     `json:"materials"`
	Install      pfig     `json:"install"`
	Invested     pfig     `json:"invested"`
	Sale         psale    `json:"sale"`
	OtherSale    psale    `json:"other_sale"`
	Profit       psig     `json:"profit"`
	OtherProfit  psig     `json:"other_profit"`
	BeforeFees   psig     `json:"before_fees"`
	Figures      struct {
		ProfitPerHour pmetric `json:"profit_per_hour"`
		MarginBP      pmetric `json:"margin_bp"`
		ProfitPerM3   pmetric `json:"profit_per_m3"`
	} `json:"figures"`
	ObservedAt *string `json:"observed_at_unix_ms"`
	RankValue  *string `json:"rank_value"`
	Limit      *string `json:"limit"`
	Lines      []struct {
		TypeID    uint32 `json:"type_id"`
		Need      string `json:"need"`
		FromStock string `json:"from_stock"`
		Stock     pfig   `json:"stock"`
		Buy       pfig   `json:"buy"`
		Cost      pfig   `json:"cost"`
	} `json:"lines"`
	Realized *struct {
		Units    string  `json:"units"`
		Gross    string  `json:"gross"`
		Profit   string  `json:"profit"`
		MarginBP *string `json:"margin_bp"`
		SoldAt   string  `json:"sold_at_unix_ms"`
	} `json:"realized"`
	LastSeen *struct {
		Invested      *string `json:"invested"`
		Gross         *string `json:"gross"`
		Fees          *string `json:"fees"`
		Profit        *string `json:"profit"`
		ProfitPerHour *string `json:"profit_per_hour"`
	} `json:"last_seen"`
}

type plist struct {
	Configured    bool    `json:"configured"`
	Markets       int     `json:"markets"`
	MarketsLimit  int     `json:"markets_limit"`
	ProductsLimit int     `json:"products_limit"`
	Ranked        []pfull `json:"ranked"`
	Unranked      []pfull `json:"unranked"`
	Dismissed     []pfull `json:"dismissed"`
}

func (l plist) find(product uint32) (pfull, bool) {
	for _, group := range [][]pfull{l.Ranked, l.Unranked, l.Dismissed} {
		for _, r := range group {
			if r.ProductID == product {
				return r, true
			}
		}
	}
	return pfull{}, false
}

func (l plist) isRanked(product uint32) bool {
	for _, r := range l.Ranked {
		if r.ProductID == product {
			return true
		}
	}
	return false
}

func (l plist) rankedIDs() []uint32 {
	var out []uint32
	for _, r := range l.Ranked {
		out = append(out, r.ProductID)
	}
	return out
}

func (w *profitWorld) list(t *testing.T, u user) plist {
	t.Helper()
	var l plist
	if err := json.Unmarshal([]byte(w.raw(t, profit, u)), &l); err != nil {
		t.Fatal(err)
	}
	for _, g := range [][]pfull{l.Ranked, l.Unranked, l.Dismissed} {
		for _, r := range g {
			if r.Formula != "not_yet_checked" || r.Label != industry.FormulaUncheckedLabel {
				t.Fatalf("a row without the formula label: %+v", r)
			}
		}
	}
	return l
}

func (w *profitWorld) detail(t *testing.T, product uint32, u user) pfull {
	t.Helper()
	var r pfull
	if err := json.Unmarshal([]byte(w.raw(t, fmt.Sprintf("%s/%d", profit, product), u)), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// until reads the list until the condition holds: market data collects in the background, so this
// is the one place the test waits for a loop (as waitPrices does for the tree).
func (w *profitWorld) until(t *testing.T, what string, u user, ok func(plist) bool) plist {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		l := w.list(t, u)
		if ok(l) {
			return l
		}
		if time.Now().After(deadline) {
			out, _ := json.Marshal(l)
			t.Fatalf("waited for %s: %s", what, out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// recollect moves the clock past one collection interval and keeps the pilot's own data fresh, so
// that the only thing that ages is what the test stops serving. The fake book's version moves too:
// a collection of an unchanged book is a 304, which market data records as a confirmation (fetched_at)
// and not as a new observation, so only a changed book gives the rows a new observation time.
func (w *profitWorld) recollect(t *testing.T, u user, characters ...uint64) {
	t.Helper()
	w.ladders.mu.Lock()
	w.ladders.version++
	w.ladders.mu.Unlock()
	w.clk.Advance(refresh + time.Minute)
	for _, c := range characters {
		w.synced(t, u, c)
	}
}

// ageMs is how old the oldest price behind a row is.
func (w *profitWorld) ageMs(r pfull) int64 {
	if r.ObservedAt == nil {
		return -1
	}
	var o int64
	fmt.Sscan(*r.ObservedAt, &o)
	return int64(w.now()) - o
}

func has(list []string, want string) bool { return contains(list, want) }

func num(t *testing.T, label string, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		g := "<null>"
		if got != nil {
			g = *got
		}
		t.Fatalf("%s = %s, want %s", label, g, want)
	}
}

func (w *profitWorld) holdCount(t *testing.T, u user) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, $1)`, "planning:profit:"+u.workspace+":")
}

// seed stores what the world of the scenario needs: recipes, the pilot's characters with their
// skills, the order books and the stock. It does not start the finder.
func (w *profitWorld) seed(t *testing.T, a user) (c1, c2 uint64) {
	t.Helper()
	w.own(t, a)
	w.books()
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES ($1, 'Unsold', 'unsold', 1, 10000, 4)`, matNoPrice)
	w.sql(t, `INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths) VALUES ($1, 700)`, matNoPrice)
	trit, pyer := [2]int{planBought, 0}, [2]int{pyerite, 0}
	mat := func(m [2]int, n int) [2]int { return [2]int{m[0], n} }
	w.recipe(t, bpA, prodA, 5, 3600, mat(trit, 100), mat(pyer, 10))
	w.recipe(t, bpB, prodB, 1, 3600, mat(trit, 10), [2]int{matNoPrice, 5})
	w.recipe(t, bpC, prodC, 5, 3600, mat(trit, 10))
	w.recipe(t, bpD, prodD, 1, 3600, mat(trit, 10))
	w.recipe(t, bpE, prodE, 1, 3600, mat(trit, 100))
	w.recipe(t, bpF, prodF, 1, 7200, mat(trit, 50))
	w.recipe(t, bpW, prodW, 1, 3600, mat(trit, 10))
	c1, c2 = a.pilot.Character, secondChar
	for i, bp := range []int{bpA, bpB, bpC, bpD, bpE} {
		w.owned(t, a, c1, 7001+i, bp, 0, 0)
	}
	w.owned(t, a, c2, 7006, bpF, 0, 0)
	w.skills(t, a, c1, map[int]int{industrySkill: 4, accountingSkill: 3, brokerSkill: 4})
	w.skills(t, a, c2, map[int]int{industrySkill: 0, accountingSkill: 0, brokerSkill: 0})
	w.manualStock(t, a, planHome, pyerite, 50) // at the build location: 20 are needed
	l := w.ladders
	l.set(forgeRegion, planBought, order{jita, false, 500, 120}, order{jita, false, 520, 500}, order{jita, true, 400, 100000})
	l.set(forgeRegion, pyerite, order{jita, false, 600, 100000}, order{jita, true, 500, 100000})
	l.set(forgeRegion, matNoPrice)
	l.set(forgeRegion, prodA, order{jita, true, 30000, 6}, order{jita, true, 29000, 6}, order{jita, false, 31000, 20})
	l.set(forgeRegion, prodB, order{jita, true, 30000, 10})
	l.set(forgeRegion, prodC, order{jita, true, 50000, 6}, order{jita, false, 60000, 5})
	l.set(forgeRegion, prodD, order{jita, true, 20000, 2}, order{jita, false, 21000, 5})
	l.set(forgeRegion, prodE, order{jita, true, 1000, 2}, order{jita, false, 1500, 5})
	l.set(forgeRegion, prodF, order{jita, true, 100000, 2}, order{jita, false, 120000, 5})
	l.set(forgeRegion, prodW, order{jita, true, 100000, 2})
	return c1, c2
}

func TestTheProfitFinderAcceptanceScenarioWhatPaysBestAcrossTheRealModules(t *testing.T) {
	w := newProfitWorld(t, true)
	a := w.signIn(t, pilot(90000401, "Alpha"))
	b := w.signIn(t, pilot(90000402, "Bravo"))
	c1, c2 := w.seed(t, a)
	w.own(t, b)
	goals, trees, _ := w.planningRows(t)
	products := []uint32{prodA, prodB, prodC, prodD, prodE, prodF, prodW}

	// ---- 1. The pilot chooses the hub and the build location and watches an item whose blueprint
	// they do not own. The list fills as the markets are collected; a row is never a loss before
	// its prices have arrived.
	w.settings(t, a, 0, "")
	w.expect(t, 200, "POST", profit+"/watch", fmt.Sprintf(`{"product_id":%d,"assumed_me":0,"assumed_te":0}`, prodW), a)
	l := w.until(t, "every row priced", a, func(l plist) bool {
		for _, id := range products {
			if r, ok := l.find(id); !ok || r.Group == "waiting" {
				return false
			}
		}
		return true
	})
	if got := l.rankedIDs(); fmt.Sprint(got) != fmt.Sprint([]uint32{prodW, prodA, prodF, prodD}) {
		t.Fatalf("the ranking (profit per hour, best first) is %v", got)
	}
	if !l.Configured || l.Markets != 10 || l.MarketsLimit != 600 || l.ProductsLimit != 100 {
		t.Fatalf("the list states its limits and what it holds: %+v", l)
	}
	if n := w.holdCount(t, a); n != 10 { // 7 products, Tritanium, Pyerite and the unsold material, each once
		t.Fatalf("the finder holds %d markets, want 10", n)
	}

	// ---- 2. Product A to the hundredth. Materials: 200 Tritanium bought by walking the ask ladder
	// (120 at 5.00 and 80 at 5.20 = 1,016.00), 20 Pyerite from free stock at the build location
	// valued at the best buy order (20 at 5.00 = 100.00). Install: EIV 1,120.00 at 4.57 % = 51.18.
	// Sale: 10 units into the bid ladder (6 at 300.00 and 4 at 290.00 = 2,960.00), sales tax 5.36 %
	// (Accounting 3) rounded up = 158.66. Time: 7,200 s at Industry 4 = 6,048 s.
	A, _ := l.find(prodA)
	if A.Group != "ranked" || A.Quality != "complete" || !A.Owned || !A.CanBuild || A.Watched || len(A.Reasons) != 0 ||
		A.CharacterID == nil || *A.CharacterID != fmt.Sprint(c1) || A.Runs != "2" || A.Units != "10" || A.Absorbed != "10" {
		t.Fatalf("A: %+v", A)
	}
	num(t, "A materials", A.Materials.Total, "111600")
	num(t, "A install", A.Install.Total, "5118")
	num(t, "A invested", A.Invested.Total, "116718")
	num(t, "A gross", A.Sale.Gross.Total, "296000")
	num(t, "A sales tax", A.Sale.Fees.Total, "15866")
	num(t, "A net", A.Sale.Net.Amount, "280134")
	num(t, "A profit", A.Profit.Amount, "163416")
	num(t, "A seconds", A.Seconds, "6048")
	num(t, "A profit per hour", A.Figures.ProfitPerHour.Value, "97271") // floor(163,416 x 3,600 / 6,048)
	num(t, "A margin", A.Figures.MarginBP.Value, "14000")               // floor(163,416 x 10,000 / 116,718)
	num(t, "A profit per m3", A.Figures.ProfitPerM3.Value, "1634160")   // 10 units of 0.01 m3
	num(t, "A rank value", A.RankValue, "97271")
	// The second figure: listed at the lowest ask (10 at 310.00), tax 166.16 and broker fee 55.80
	// (Broker Relations 4 = 1.80 %), both rounded up.
	num(t, "A listed gross", A.OtherSale.Gross.Total, "310000")
	num(t, "A listed fees", A.OtherSale.Fees.Total, "22196")
	num(t, "A listed profit", A.OtherProfit.Amount, "171086")
	detail := w.detail(t, prodA, a)
	if len(detail.Lines) != 2 {
		t.Fatalf("A's material lines: %+v", detail.Lines)
	}
	for _, ln := range detail.Lines {
		switch ln.TypeID {
		case planBought:
			num(t, "A tritanium need", &ln.Need, "200")
			num(t, "A tritanium from stock", &ln.FromStock, "0")
			num(t, "A tritanium bought", ln.Buy.Total, "101600")
		case pyerite:
			num(t, "A pyerite need", &ln.Need, "20")
			num(t, "A pyerite from stock", &ln.FromStock, "20")
			num(t, "A pyerite stock value", ln.Stock.Total, "10000")
			num(t, "A pyerite cost", ln.Cost.Total, "10000")
		default:
			t.Fatalf("a line nobody asked for: %+v", ln)
		}
	}

	// ---- 3. Product F belongs to the other character, whose skills are all level 0: its tax is
	// the base 8.00 % and its time the recipe's, not Alpha's. Rates and time come from the owner.
	F, _ := l.find(prodF)
	if F.CharacterID == nil || *F.CharacterID != fmt.Sprint(c2) || F.Group != "ranked" {
		t.Fatalf("F: %+v", F)
	}
	num(t, "F invested", F.Invested.Total, "52285") // 50,000 + install 22.85
	num(t, "F sales tax", F.Sale.Fees.Total, "16000")
	num(t, "F profit", F.Profit.Amount, "131715")
	num(t, "F seconds", F.Seconds, "14400")
	num(t, "F profit per hour", F.Figures.ProfitPerHour.Value, "32928")
	num(t, "F margin", F.Figures.MarginBP.Value, "25191")
	num(t, "F listed profit", F.OtherProfit.Amount, "161315") // tax 192.00 and broker 72.00 at 3.00 %
	D, _ := l.find(prodD)
	num(t, "D profit", D.Profit.Amount, "27399")
	num(t, "D profit per hour", D.Figures.ProfitPerHour.Value, "16308")

	// ---- 4. What is not ranked says why, and nothing is dropped.
	B, _ := l.find(prodB)
	if B.Group != "cannot_tell" || !has(B.Reasons, "no_price") || B.Profit.State != "unknown" {
		t.Fatalf("B has a material nobody sells: %+v", B)
	}
	for _, ln := range w.detail(t, prodB, a).Lines { // the row names the part that has no price
		if ln.TypeID == matNoPrice && (ln.Cost.State != "unknown" || !has(ln.Cost.Reasons, "no_price")) {
			t.Fatalf("B's unsold material: %+v", ln)
		}
		if ln.TypeID == planBought && ln.Cost.State != "complete" {
			t.Fatalf("B's priced material: %+v", ln)
		}
	}
	C, _ := l.find(prodC)
	if C.Group != "partial" || !has(C.Reasons, "batch_not_absorbed") || C.Units != "10" || C.Absorbed != "6" {
		t.Fatalf("C's bids absorb 6 of 10 units: %+v", C)
	}
	E, _ := l.find(prodE)
	if E.Group != "loses" || E.Profit.Amount == nil || *E.Profit.Amount != "-104278" { // 1,892.00 net - 1,061.70 x 100
		t.Fatalf("E loses ISK: %+v", E)
	}
	// The watchlist item W is a what-if: priced with an assumed blueprint (ME 0, TE 0), labelled
	// "not owned", never buildable and no goal. It has no owner, so it borrows the skills of a
	// character (ADR 0047, amendment T11). No character was chosen and the build place is manual, so
	// the default is the lowest character id whose skills are known and fresh: Alpha.
	//   materials  20 Tritanium from the asks, 20 x 5.00                = 100.00
	//   install    EIV 20 x 5.00 = 100.00 at 4.57 %                     =   4.57
	//   invested                                                        = 104.57
	//   gross      2 units into one bid level of 1,000.00               = 2,000.00
	//   sales tax  Alpha's Accounting 3 = 5.36 %, 107.20 exactly        =   107.20
	//   net        2,000.00 - 107.20                                    = 1,892.80
	//   profit     1,892.80 - 104.57                                    = 1,788.23
	//   time       7,200 s at Alpha's Industry 4 = 6,048 s; per hour    = floor(178,823 x 3,600 / 6,048) = 106,442
	//   margin     floor(178,823 x 10,000 / 10,457)                     = 171,007
	W, _ := l.find(prodW)
	if W.Owned || W.CanBuild || !W.Watched || W.Group != "ranked" || W.Quality != "complete" || len(W.Reasons) != 0 || W.CharacterID != nil ||
		W.BorrowedFrom == nil || *W.BorrowedFrom != fmt.Sprint(c1) || W.ME != 0 || W.Units != "2" || W.Absorbed != "2" {
		t.Fatalf("W: %+v", W)
	}
	num(t, "W materials", W.Materials.Total, "10000")
	num(t, "W install", W.Install.Total, "457")
	num(t, "W invested", W.Invested.Total, "10457")
	num(t, "W gross", W.Sale.Gross.Total, "200000")
	num(t, "W sales tax", W.Sale.Fees.Total, "10720")
	num(t, "W net", W.Sale.Net.Amount, "189280")
	num(t, "W profit", W.Profit.Amount, "178823")
	num(t, "W seconds", W.Seconds, "6048")
	num(t, "W profit per hour", W.Figures.ProfitPerHour.Value, "106442")
	num(t, "W margin", W.Figures.MarginBP.Value, "171007")
	num(t, "W before fees", W.BeforeFees.Amount, "189543")
	if W.Label == "" || W.Formula != "not_yet_checked" {
		t.Fatalf("W carries the formula label: %+v", W)
	}

	// ---- 4b. The pilot picks the character whose skills price the what-if. Each choice is saved
	// with the version the page saw and changes only W (A and F keep their owners' fees).
	pick := func(version int, character any) {
		w.expect(t, 200, "PUT", profit+"/settings", fmt.Sprintf(`{"objective":"profit_per_hour","basis":"instant","batch_runs":2,"hubs":["%d"],"valuation_hub":"%d",`+
			`"build":{"source":"manual","location_id":"%d"},"facility_profile":"Home","min_margin_bp":null,"exposure_cap":null,"fee_character_id":%v,"version":%d}`,
			jita, jita, planHome, character, version), a)
	}
	// The second character: every skill at level 0, so the base sales tax 8.00 % (2,000.00 x 8 % =
	// 160.00) and the recipe's own time (7,200 s). Profit 1,840.00 - 104.57 = 1,735.43; per hour
	// floor(173,543 x 3,600 / 7,200) = 86,771; margin floor(173,543 x 10,000 / 10,457) = 165,958.
	// It now ranks between A (97,271) and F (32,928).
	pick(1, fmt.Sprintf(`"%d"`, c2))
	l = w.list(t, a)
	W, _ = l.find(prodW)
	if W.Group != "ranked" || W.BorrowedFrom == nil || *W.BorrowedFrom != fmt.Sprint(c2) || W.Owned || W.CanBuild {
		t.Fatalf("W with the second character: %+v", W)
	}
	num(t, "W chosen sales tax", W.Sale.Fees.Total, "16000")
	num(t, "W chosen profit", W.Profit.Amount, "173543")
	num(t, "W chosen seconds", W.Seconds, "7200")
	num(t, "W chosen profit per hour", W.Figures.ProfitPerHour.Value, "86771")
	num(t, "W chosen margin", W.Figures.MarginBP.Value, "165958")
	if got := l.rankedIDs(); fmt.Sprint(got) != fmt.Sprint([]uint32{prodA, prodW, prodF, prodD}) {
		t.Fatalf("the ranking with W on the second character is %v", got)
	}
	if A2, _ := l.find(prodA); A2.Profit.Amount == nil || *A2.Profit.Amount != "163416" || A2.BorrowedFrom != nil {
		t.Fatalf("A keeps its owner's skills whatever is chosen: %+v", A2)
	}
	// A character the pilot chose and that has no skills in this workspace (here another pilot's
	// character): W is not moved to another character. It stays unranked with no_fee_rate and shows
	// the profit before fees, 2,000.00 - 104.57 = 1,895.43.
	pick(2, fmt.Sprintf(`"%d"`, b.pilot.Character))
	l = w.list(t, a)
	W, _ = l.find(prodW)
	if W.Group != "cannot_tell" || !has(W.Reasons, "no_fee_rate") || W.BorrowedFrom == nil || *W.BorrowedFrom != fmt.Sprint(b.pilot.Character) ||
		W.Profit.Amount != nil || W.BeforeFees.Amount == nil || *W.BeforeFees.Amount != "189543" || W.Owned || W.CanBuild {
		t.Fatalf("W with a character that has no skills: %+v", W)
	}
	if got := l.rankedIDs(); fmt.Sprint(got) != fmt.Sprint([]uint32{prodA, prodF, prodD}) {
		t.Fatalf("the ranking without W is %v", got)
	}
	// Back to the default (no choice): Alpha again, and W is the best row.
	pick(3, "null")
	if l = w.list(t, a); fmt.Sprint(l.rankedIDs()) != fmt.Sprint([]uint32{prodW, prodA, prodF, prodD}) {
		t.Fatalf("the ranking with the default character is %v", l.rankedIDs())
	}
	if g, tr, _ := w.planningRows(t); g != goals || tr != trees {
		t.Fatalf("the finder proposes and creates nothing: %d goals, %d trees", g, tr)
	}

	// ---- 5. Finance: the last sale of A with a known result shows beside the estimate. A later
	// sale that has no cost basis shows nothing, and F, whose only sale is unresolved, has none.
	w.sql(t, `INSERT INTO finance_lots (lot_id, workspace_id, origin, type_id, quantity, unit_cost, fees, acquired_at, version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', $3, 10, 20000, 0, 1, 1, 'test', 1, 1)`, fmt.Sprintf("%032x", 0x1a04), a.workspace, prodA)
	sale := func(n, typ, qty int, at int64, fees any) {
		w.sql(t, `INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price, fees_manual, sold_at, version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', $3, $4, 30000, $5, $6, 1, 'test', 1, 1)`, fmt.Sprintf("%032x", 0x2a04+n), a.workspace, typ, qty, fees, at)
	}
	sale(1, prodA, 10, 1000, 15000)
	sale(2, prodA, 1, 2000, 100) // the lot is used up: no cost basis
	sale(3, prodF, 1, 3000, 100)
	dA := w.detail(t, prodA, a)
	if dA.Realized == nil || dA.Realized.Units != "10" || dA.Realized.Gross != "300000" || dA.Realized.Profit != "85000" ||
		dA.Realized.MarginBP == nil || *dA.Realized.MarginBP != "2833" || dA.Realized.SoldAt != "1000" {
		t.Fatalf("A's last realized sale: %+v", dA.Realized)
	}
	if dF := w.detail(t, prodF, a); dF.Realized != nil {
		t.Fatalf("F has no resolved sale: %+v", dF.Realized)
	}

	// ---- 6. "Seen" is written only by the page's own call, and the detail then shows what changed.
	if raw := w.expect(t, 200, "POST", fmt.Sprintf("%s/%d/seen", profit, prodA), "", a); !strings.Contains(raw, `"recorded":true`) {
		t.Fatalf("seen: %s", raw)
	}
	if w.detail(t, prodA, a).LastSeen == nil {
		t.Fatal("what the pilot saw is kept")
	}
	w.detail(t, prodE, a) // reading never writes
	if n := w.count(t, `SELECT COUNT(*) FROM planning_profit_seen WHERE workspace_id = $1`, a.workspace); n != 1 {
		t.Fatalf("%d seen rows: a GET must not write", n)
	}

	// ---- 7. A stale price: D's market stops answering and the clock moves past the limit. The other
	// rows are collected again and stay ranked; D is greyed with its age and is not ranked. When
	// the market answers again and a new collection arrives, D ranks again.
	w.down.set(prodD, true)
	for step := 0; step < 3; step++ { // 18 minutes in 6 minute collections, so only D's book ages
		w.recollect(t, a, c1, c2)
		w.until(t, "the collection of the others", a, func(l plist) bool { r, ok := l.find(prodA); return ok && w.ageMs(r) >= 0 && w.ageMs(r) < 60_000 })
	}
	l = w.until(t, "D stale, the rest collected again", a, func(l plist) bool {
		d, ok := l.find(prodD)
		return ok && d.Group == "stale" && fmt.Sprint(l.rankedIDs()) == fmt.Sprint([]uint32{prodW, prodA, prodF})
	})
	D, _ = l.find(prodD)
	if !has(D.Reasons, "price_stale") || w.ageMs(D) < 900_000 {
		t.Fatalf("stale D (age %d ms, past the 900 s limit): %+v", w.ageMs(D), D)
	}
	w.down.set(prodD, false)
	w.recollect(t, a, c1, c2)
	w.until(t, "D ranked again", a, func(l plist) bool {
		return fmt.Sprint(l.rankedIDs()) == fmt.Sprint([]uint32{prodW, prodA, prodF, prodD})
	})

	// ---- 8. Dismiss A. It stays away on reload and through a price tick that is not 1.5 times
	// better; a change of the blueprint brings it back, and so does a rise of 1.5 times.
	dismiss := func(product uint32) {
		w.expect(t, 200, "POST", profit+"/dismissed", fmt.Sprintf(`{"product_id":%d}`, product), a)
	}
	dismiss(prodA)
	l = w.list(t, a)
	if len(l.Dismissed) != 1 || l.Dismissed[0].ProductID != prodA || fmt.Sprint(l.rankedIDs()) != fmt.Sprint([]uint32{prodW, prodF, prodD}) {
		t.Fatalf("A is dismissed: %+v", l)
	}
	if l = w.list(t, a); len(l.Dismissed) != 1 { // a reload
		t.Fatal("the dismissal did not survive a reload")
	}
	// A tick: the best bid rises by 3.00. Profit per hour 97,271 becomes about 98,800: far below 1.5 times.
	w.ladders.set(forgeRegion, prodA, order{jita, true, 30300, 6}, order{jita, true, 29000, 6}, order{jita, false, 31000, 20})
	w.recollect(t, a, c1, c2)
	w.until(t, "the tick collected", a, func(l plist) bool {
		d := l.Dismissed
		return len(d) == 1 && d[0].Profit.Amount != nil && *d[0].Profit.Amount == "165119" // 2,978.00 - 159.63 - 1,167.18
	})
	// ME 1 on the blueprint: the structure changed, so the row returns although the gain is small.
	w.sql(t, `UPDATE industry_character_blueprints SET me_level = 1 WHERE workspace_id = $1 AND item_id = 7001`, a.workspace)
	l = w.until(t, "A back after a blueprint change", a, func(l plist) bool { return l.isRanked(prodA) })
	if r, _ := l.find(prodA); r.ME != 1 || len(l.Dismissed) != 0 {
		t.Fatalf("A after ME 1: %+v", r)
	}
	for _, ln := range w.detail(t, prodA, a).Lines {
		if ln.TypeID == planBought {
			num(t, "A tritanium need at ME 1", &ln.Need, "198") // ceil(200 x 0.99)
		}
	}
	// Dismissed again at the current figure; the best bids double, so the figure is well over 1.5 times.
	before, _ := l.find(prodA)
	var was int64
	fmt.Sscan(*before.RankValue, &was)
	dismiss(prodA)
	w.ladders.set(forgeRegion, prodA, order{jita, true, 60000, 6}, order{jita, true, 58000, 6}, order{jita, false, 62000, 20})
	w.recollect(t, a, c1, c2)
	l = w.until(t, "A back after a rise of 1.5 times", a, func(l plist) bool { return l.isRanked(prodA) })
	var now int64
	r, _ := l.find(prodA)
	fmt.Sscan(*r.RankValue, &now)
	if now*2 < was*3 {
		t.Fatalf("the row came back at %d, which is not 1.5 times %d", now, was)
	}
	// A restored row is a pilot's own act.
	dismiss(prodD)
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/dismissed/%d", profit, prodD), "", a)
	if l := w.list(t, a); !l.isRanked(prodD) {
		t.Fatalf("D restored: %+v", l)
	}

	// ---- 9. "Why it changed": the last view kept the figures of the first look, the row shows today's.
	dA = w.detail(t, prodA, a)
	if dA.LastSeen == nil || dA.LastSeen.Profit == nil || *dA.LastSeen.Profit != "163416" || dA.LastSeen.ProfitPerHour == nil || *dA.LastSeen.ProfitPerHour != "97271" ||
		dA.LastSeen.Invested == nil || *dA.LastSeen.Invested != "116718" {
		t.Fatalf("A's last view: %+v", dA.LastSeen)
	}
	if dA.Profit.Amount == nil || *dA.Profit.Amount == "163416" {
		t.Fatalf("A's profit did not change: %+v", dA.Profit)
	}

	// ---- 10. Markets follow the inputs. Hiding a blueprint takes its row and the markets only it
	// needs; hiding everything releases the holder; showing them again holds them again.
	w.expect(t, 200, "POST", profit+"/hidden", fmt.Sprintf(`{"blueprint_id":%d}`, bpB), a)
	if _, ok := w.list(t, a).find(prodB); ok || w.holdCount(t, a) != 8 { // B's product and the unsold material
		t.Fatalf("B hidden: %d markets held", w.holdCount(t, a))
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/hidden/%d", profit, bpB), "", a)
	if w.holdCount(t, a) != 10 {
		t.Fatalf("B shown again: %d markets held", w.holdCount(t, a))
	}
	all := []int{bpA, bpB, bpC, bpD, bpE, bpF}
	for _, bp := range all {
		w.expect(t, 200, "POST", profit+"/hidden", fmt.Sprintf(`{"blueprint_id":%d}`, bp), a)
	}
	w.expect(t, 200, "DELETE", fmt.Sprintf("%s/watch/%d", profit, prodW), "", a)
	if n := w.holdCount(t, a); n != 0 {
		t.Fatalf("no candidate left, yet %d markets are held", n)
	}
	if l = w.list(t, a); len(l.Ranked)+len(l.Unranked)+len(l.Dismissed) != 0 {
		t.Fatalf("everything hidden: %+v", l)
	}
	for _, bp := range all {
		w.expect(t, 200, "DELETE", fmt.Sprintf("%s/hidden/%d", profit, bp), "", a)
	}
	w.expect(t, 200, "POST", profit+"/watch", fmt.Sprintf(`{"product_id":%d,"assumed_me":0,"assumed_te":0}`, prodW), a)
	if n := w.holdCount(t, a); n != 10 {
		t.Fatalf("everything shown again: %d markets held", n)
	}

	// ---- 11. Another workspace sees none of it, and shares the market data without a second poll.
	w.settings(t, b, 0, "")
	if lb := w.list(t, b); len(lb.Ranked)+len(lb.Unranked)+len(lb.Dismissed) != 0 {
		t.Fatalf("B has no blueprint and sees rows: %+v", lb)
	}
	w.owned(t, b, b.pilot.Character, 8001, bpA, 0, 0) // B owns A's blueprint but has no skills and no stock
	lb := w.until(t, "B's row priced", b, func(l plist) bool { r, ok := l.find(prodA); return ok && r.Group != "waiting" })
	rb, _ := lb.find(prodA)
	if len(lb.Ranked)+len(lb.Unranked) != 1 || rb.Group == "ranked" || !has(rb.Reasons, "no_fee_rate") || rb.Watched {
		t.Fatalf("B's row: %+v", lb)
	}
	for _, ln := range w.detail(t, prodA, b).Lines {
		if ln.TypeID == pyerite && ln.FromStock != "0" {
			t.Fatalf("B used A's stock: %+v", ln)
		}
	}
	if dB := w.detail(t, prodA, b); dB.Realized != nil || dB.LastSeen != nil {
		t.Fatalf("B sees A's history: %+v %+v", dB.Realized, dB.LastSeen)
	}
	w.expect(t, 404, "GET", fmt.Sprintf("%s/%d", profit, prodF), "", b)
	w.expect(t, 404, "POST", profit+"/dismissed", fmt.Sprintf(`{"product_id":%d}`, prodF), b)
	if raw := w.expect(t, 200, "GET", profit+"/settings", "", b); strings.Contains(raw, fmt.Sprint(prodW)) {
		t.Fatalf("B sees A's watchlist: %s", raw)
	}
	if w.holdCount(t, b) != 3 || w.holdCount(t, a) != 10 { // A's product, Tritanium, Pyerite
		t.Fatalf("holds: B %d, A %d", w.holdCount(t, b), w.holdCount(t, a))
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_subscriptions WHERE type_id = $1`, planBought); n != 1 {
		t.Fatalf("Tritanium is collected %d times for two workspaces", n)
	}
	if la := w.list(t, a); len(la.Dismissed) != 0 || len(la.Ranked)+len(la.Unranked) != 7 {
		t.Fatalf("B's work changed A's list: %+v", la)
	}
	if g, tr, _ := w.planningRows(t); g != goals || tr != trees {
		t.Fatalf("the finder created %d goals and %d trees", g-goals, tr-trees)
	}
}

// bulk stores n blueprints of one character with their recipes: bp 830001+i makes product 930001+i,
// 2 runs worth of batch, with per materials each. With shared set the materials come from a pool of
// that many types (5 to 9 per recipe, as real recipes are); otherwise every recipe has its own.
func (w *profitWorld) bulk(t *testing.T, u user, character uint64, n, per, pool int) {
	t.Helper()
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id)
SELECT 930000 + i, 'Bulk product ' || i, 'bulk product ' || i, 1, 10000, 6 FROM generate_series(1, $1::int) AS i ON CONFLICT (type_id) DO NOTHING`, n)
	w.sql(t, `INSERT INTO industry_sde_recipes (blueprint_type_id, product_type_id, product_per_run, time_seconds)
SELECT 830000 + i, 930000 + i, 1, 3600 FROM generate_series(1, $1::int) AS i`, n)
	if pool > 0 {
		w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id)
SELECT 950000 + m, 'Pool ' || m, 'pool ' || m, 1, 10000, 4 FROM generate_series(1, $1::int) AS m ON CONFLICT (type_id) DO NOTHING`, pool)
		w.sql(t, `INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths) SELECT 950000 + m, 500 + m FROM generate_series(1, $1::int) AS m`, pool)
		// 5 to 9 distinct materials per recipe, spread over the pool.
		w.sql(t, `INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity)
SELECT 830000 + i, 950000 + 1 + ((i * 7 + k * 31) % $2::int), 10 + k FROM generate_series(1, $1::int) AS i, generate_series(0, 4 + (i % 5)) AS k ON CONFLICT DO NOTHING`, n, pool)
	} else {
		w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id)
SELECT 940000 + (i - 1) * $2::int + k, 'Own ' || i || '/' || k, 'own ' || i || '/' || k, 1, 10000, 4
FROM generate_series(1, $1::int) AS i, generate_series(1, $2::int) AS k ON CONFLICT (type_id) DO NOTHING`, n, per)
		w.sql(t, `INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths) SELECT 940000 + (i - 1) * $2::int + k, 500
FROM generate_series(1, $1::int) AS i, generate_series(1, $2::int) AS k ON CONFLICT (type_id) DO NOTHING`, n, per)
		w.sql(t, `INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity)
SELECT 830000 + i, 940000 + (i - 1) * $2::int + k, 10 FROM generate_series(1, $1::int) AS i, generate_series(1, $2::int) AS k`, n, per)
	}
	w.sql(t, `INSERT INTO industry_character_blueprints (workspace_id, character_id, item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level)
SELECT $1, $2, 9000 + i, 830000 + i, $3, 'Hangar', -1, -1, 0, 0 FROM generate_series(1, $4::int) AS i`, u.workspace, character, planHome, n)
	w.synced(t, u, character)
}

type limitRow struct {
	Group   string   `json:"group"`
	Reasons []string `json:"reasons"`
	Limit   *string  `json:"limit"`
}

func limitsOf(t *testing.T, w *profitWorld, u user) (evaluated, notEvaluated int, l plist, notRows []pfull) {
	t.Helper()
	l = w.list(t, u)
	for _, r := range append(append([]pfull{}, l.Ranked...), l.Unranked...) {
		if r.Group == "not_evaluated" {
			notEvaluated++
			notRows = append(notRows, r)
		} else {
			evaluated++
		}
	}
	return
}

// The budget of design decision D4: at most 100 evaluated products and 600 region-item markets per
// workspace. What does not fit is listed, with the limit named, and never silently dropped.
func TestTheProfitFinderNamesTheProductAndMarketLimitsItStopsAt(t *testing.T) {
	t.Run("101 blueprints: the 101st is not evaluated and names the product limit", func(t *testing.T) {
		w := newProfitWorld(t, true)
		a := w.signIn(t, pilot(90000421, "Alpha"))
		w.own(t, a)
		w.books()
		w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES (34, 'Tritanium', 'tritanium', 1, 10000, 4) ON CONFLICT DO NOTHING`)
		w.bulk(t, a, a.pilot.Character, 101, 1, 1) // one shared material: 101 products and 1 material are 102 markets
		w.settings(t, a, 0, "")
		ev, not, l, rows := limitsOf(t, w, a)
		if ev != 100 || not != 1 || l.Markets != 101 { // the 101st product is not held
			t.Fatalf("evaluated %d, not evaluated %d, markets %d", ev, not, l.Markets)
		}
		r := rows[0]
		if r.ProductID != 930101 || !has(r.Reasons, "over_limit") || r.Limit == nil || *r.Limit != "products" || r.Profit.State != "unknown" {
			t.Fatalf("the row over the product limit: %+v", r)
		}
		if n := w.holdCount(t, a); n != 101 {
			t.Fatalf("%d markets held", n)
		}
	})
	t.Run("100 blueprints with 7 own materials each: the market cap of 600 stops the list at 75", func(t *testing.T) {
		w := newProfitWorld(t, true)
		a := w.signIn(t, pilot(90000422, "Alpha"))
		w.own(t, a)
		w.books()
		w.bulk(t, a, a.pilot.Character, 100, 7, 0) // 8 markets a product, none shared: 800 in all
		w.settings(t, a, 0, "")
		ev, not, l, rows := limitsOf(t, w, a)
		if ev != 75 || not != 25 || l.Markets != 600 || l.MarketsLimit != 600 { // 75 x 8 = 600 exactly
			t.Fatalf("evaluated %d, not evaluated %d, markets %d of %d", ev, not, l.Markets, l.MarketsLimit)
		}
		for _, r := range rows {
			if !has(r.Reasons, "over_limit") || r.Limit == nil || *r.Limit != "markets" {
				lim := "<nil>"
				if r.Limit != nil {
					lim = *r.Limit
				}
				t.Fatalf("a row over the market limit: %d %v limit %s", r.ProductID, r.Reasons, lim)
			}
		}
		// The order is stated: blueprint type id, so the last 25 are the ones left out.
		if r, _ := l.find(930075); r.Group == "not_evaluated" {
			t.Fatalf("the 75th product is inside the budget: %+v", r)
		}
		if r, _ := l.find(930076); r.Group != "not_evaluated" {
			t.Fatalf("the 76th product is over it: %+v", r)
		}
		if n := w.holdCount(t, a); n != 600 {
			t.Fatalf("%d markets held, want exactly the cap", n)
		}
		// Hiding a blueprint frees budget for the next one in the order.
		w.expect(t, 200, "POST", profit+"/hidden", `{"blueprint_id":830001}`, a)
		if _, _, l, _ = limitsOf(t, w, a); func() bool { r, _ := l.find(930076); return r.Group == "not_evaluated" }() {
			t.Fatal("hiding a blueprint did not free budget for the 76th product")
		}
	})
}

var profitTables = []string{"planning_profit_settings", "planning_profit_watch", "planning_profit_hidden", "planning_profit_dismissals", "planning_profit_seen"}

// Deleting an account removes everything the finder stored for it (settings, watchlist, hidden
// blueprints, dismissals, last-seen rows) and releases the markets it held; another workspace's rows
// and holds stay whole. The wall clock is used because the deletion is confirmed in Discord.
func TestDeletingAnAccountRemovesItsProfitFinderRowsAndReleasesItsMarkets(t *testing.T) {
	w := newProfitWorld(t, false)
	a := w.signIn(t, pilot(90000431, "Alpha"))
	b := w.signIn(t, pilot(90000432, "Bravo"))
	w.seed(t, a)
	w.own(t, b)
	w.owned(t, b, b.pilot.Character, 8001, bpA, 0, 0)
	w.owned(t, b, b.pilot.Character, 8002, bpC, 0, 0)
	w.skills(t, b, b.pilot.Character, map[int]int{industrySkill: 1})
	for _, u := range []user{a, b} {
		w.settings(t, u, 0, "")
		w.expect(t, 200, "POST", profit+"/watch", fmt.Sprintf(`{"product_id":%d,"assumed_me":2,"assumed_te":4}`, prodW), u)
	}
	// A dismissal is made on a row that has its prices: one dismissed while its prices were still to
	// come ends by design as soon as the row ranks.
	for _, u := range []user{a, b} {
		w.until(t, "every row priced", u, func(l plist) bool {
			_, ok := l.find(prodA)
			for _, g := range [][]pfull{l.Ranked, l.Unranked} {
				for _, x := range g {
					if x.Group == "waiting" {
						return false
					}
				}
			}
			return ok
		})
		w.expect(t, 200, "POST", profit+"/dismissed", fmt.Sprintf(`{"product_id":%d}`, prodA), u)
		w.expect(t, 200, "POST", fmt.Sprintf("%s/%d/seen", profit, prodA), "", u)
	}
	w.expect(t, 200, "POST", profit+"/hidden", fmt.Sprintf(`{"blueprint_id":%d}`, bpE), a)
	w.expect(t, 200, "POST", profit+"/hidden", fmt.Sprintf(`{"blueprint_id":%d}`, bpC), b)
	rows := func(u user) (n int) {
		for _, tbl := range profitTables {
			n += w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", u.workspace)
		}
		return n
	}
	if rows(a) != 5 || rows(b) != 5 || w.holdCount(t, a) == 0 || w.holdCount(t, b) == 0 {
		t.Fatalf("setup: %d and %d rows, %d and %d markets held", rows(a), rows(b), w.holdCount(t, a), w.holdCount(t, b))
	}
	for _, tbl := range profitTables {
		if w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", a.workspace) == 0 {
			t.Fatalf("A has nothing in %s", tbl)
		}
	}
	beforeB, holdsB := rows(b), w.holdCount(t, b)

	w.discordLink(t, "3411", a.pilot)
	yes, _ := w.ask(t, "3411", "eve-delete-account")
	if text := w.press(t, "3411", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	deadline := time.Now().Add(30 * time.Second)
	for w.count(t, `SELECT COUNT(*) FROM accounts_workspaces WHERE workspace_id = $1`, a.workspace) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the account was never deleted")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, tbl := range profitTables {
		if n := w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", a.workspace); n != 0 {
			t.Fatalf("%d rows of the deleted workspace remain in %s", n, tbl)
		}
	}
	if n := w.holdCount(t, a); n != 0 {
		t.Fatalf("the deleted workspace still holds %d markets", n)
	}
	if rows(b) != beforeB || w.holdCount(t, b) != holdsB {
		t.Fatalf("the other workspace was touched: %d rows and %d holds, was %d and %d", rows(b), w.holdCount(t, b), beforeB, holdsB)
	}
	if l := w.list(t, b); len(l.Dismissed) != 1 {
		t.Fatalf("B's list after A's deletion: %+v", l)
	}
}

func percentile(ds []time.Duration, p float64) time.Duration {
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p)]
}

// The end-to-end time of the list over the real adapters (design section 4.10, T7 figures): 100
// products with 5 to 9 materials each from a pool of 250, one hub, so about 350 markets held and
// collected, and one install quote per row. The design target is a p95 under one second on the
// target host without the race detector; the figures are logged for the spec. The assertion is only
// the order of magnitude, so that a loaded runner or the race detector cannot fail the suite for
// noise (a miss of the target is then read from the log and reported, never hidden).
func TestTheProfitListTimeOverTheRealAdaptersAt100Products(t *testing.T) {
	w := newProfitWorld(t, true)
	a := w.signIn(t, pilot(90000441, "Alpha"))
	w.own(t, a)
	c1 := a.pilot.Character
	w.books()
	w.bulk(t, a, c1, 100, 0, 250)
	w.skills(t, a, c1, map[int]int{industrySkill: 4, accountingSkill: 3, brokerSkill: 4})
	for m := 1; m <= 250; m++ {
		p := int64(500 + m)
		w.ladders.set(forgeRegion, uint32(950000+m), order{jita, false, p, 1000}, order{jita, false, p + 10, 100_000}, order{jita, false, p + 20, 10_000_000}, order{jita, true, p - 5, 1_000_000})
	}
	for i := 1; i <= 100; i++ {
		// Products sell for a spread of prices, deep enough for 20 units; some lose, most win.
		p := int64(20_000 + 700*i)
		w.ladders.set(forgeRegion, uint32(930000+i), order{jita, true, p, 15}, order{jita, true, p - 100, 100}, order{jita, false, p + 500, 50})
	}
	w.settings(t, a, 0, "")
	start := time.Now()
	l := w.until(t, "every row priced", a, func(l plist) bool {
		if len(l.Ranked)+len(l.Unranked) != 100 {
			return false
		}
		for _, r := range l.Unranked {
			if r.Group == "waiting" {
				return false
			}
		}
		return true
	})
	collected := time.Since(start)
	if len(l.Ranked) == 0 || l.Markets < 300 || l.Markets > 350 {
		t.Fatalf("the fixture: %d ranked rows, %d markets", len(l.Ranked), l.Markets)
	}

	const reads = 50
	var viaHTTP, viaUseCase []time.Duration
	for i := 0; i < reads; i++ {
		t0 := time.Now()
		if status, raw := w.send(t, "GET", profit, "", a); status != 200 {
			t.Fatalf("list: %d %s", status, raw)
		}
		viaHTTP = append(viaHTTP, time.Since(t0))
	}
	for i := 0; i < reads; i++ {
		t0 := time.Now()
		if _, err := w.r.PlanningProfit().List(context.Background(), w.act(t, a), planapp.ProfitView{}); err != nil {
			t.Fatal(err)
		}
		viaUseCase = append(viaUseCase, time.Since(t0))
	}
	t.Logf("100 products, %d markets (collected %v after the settings): %d ranked rows", l.Markets, collected.Round(100*time.Millisecond), len(l.Ranked))
	t.Logf("list over HTTP (session, 100 rows of JSON): p50 %v p95 %v max %v", percentile(viaHTTP, .5), percentile(viaHTTP, .95), percentile(viaHTTP, 1))
	t.Logf("list as a use case (real PostgreSQL, industry, inventory, finance): p50 %v p95 %v max %v", percentile(viaUseCase, .5), percentile(viaUseCase, .95), percentile(viaUseCase, 1))
	if p := percentile(viaHTTP, .95); p > 5*time.Second {
		t.Fatalf("p95 of the list is %v, five times the design target", p)
	}
}
