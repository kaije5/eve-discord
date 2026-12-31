package app_test

// The inventory module through the real process: consent in the browser, the recurring grants.sync
// job, the stock routes, the disconnect purge and the deletion of a whole account, with a fake EVE
// single sign-on and a fake ESI. No sleeps: the tests wait for work the background loops do.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	jitaStation   = 60003760
	tritaniumType = 34
	containerType = 3296
)

// assetsESI serves each character's asset list and records who asked with which token.
type assetsESI struct {
	srv *httptest.Server

	mu      sync.Mutex
	assets  map[uint64]string // character -> JSON array
	hits    map[uint64]int
	bearers []string
	// market answers the /markets/ requests of a world that also needs hub prices; nil answers 404.
	market http.Handler
}

// serveMarkets sets the handler of the market requests. It is safe to call while the server runs.
func (f *assetsESI) serveMarkets(h http.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.market = h
}

var assetsPath = regexp.MustCompile(`^/characters/(\d+)/assets$`)

func newAssetsESI(t *testing.T) *assetsESI {
	t.Helper()
	f := &assetsESI{assets: map[uint64]string{}, hits: map[uint64]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *assetsESI) set(character uint64, list string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assets[character] = list
}

func (f *assetsESI) handle(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/markets/") {
		f.mu.Lock()
		h := f.market
		f.mu.Unlock()
		if h != nil {
			h.ServeHTTP(w, r)
			return
		}
	}
	m := assetsPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var ch uint64
	fmt.Sscan(m[1], &ch)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[ch]++
	auth := r.Header.Get("Authorization")
	f.bearers = append(f.bearers, auth)
	if !strings.HasPrefix(auth, "Bearer ") || len(auth) < 12 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	list, ok := f.assets[ch]
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	now := time.Now().UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Pages", "1")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(time.Hour).Format(http.TimeFormat))
	fmt.Fprint(w, list)
}

func (f *assetsESI) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bearers...)
}

func asset(item uint64, typ uint32, qty, loc uint64, locType, flag string, singleton bool) string {
	return fmt.Sprintf(`{"item_id":%d,"type_id":%d,"quantity":%d,"location_id":%d,"location_type":%q,"location_flag":%q,"is_singleton":%t}`,
		item, typ, qty, loc, locType, flag, singleton)
}

// assetsOfA is a container with 500 Tritanium inside and 4,500 loose in the Jita hangar: 5,000
// eligible Tritanium and one assembled container.
func assetsOfA() string {
	return "[" + strings.Join([]string{
		asset(1, containerType, 1, jitaStation, "station", "Hangar", true),
		asset(2, tritaniumType, 500, 1, "item", "Unlocked", false),
		asset(3, tritaniumType, 4500, jitaStation, "station", "Hangar", false),
	}, ",") + "]"
}

func assetsOfB() string {
	return "[" + asset(1, tritaniumType, 42, jitaStation, "station", "Hangar", false) + "]"
}

type invWorld struct {
	world
	esi  *assetsESI
	conn *pgx.Conn
}

// newInvWorld starts the app with the web, grants and inventory on unless overridden.
func newInvWorld(t *testing.T, overrides ...string) invWorld {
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
	sso := ssotest.New(t, clock.System{})
	dc := newFakeDiscord(t)
	esi := newAssetsESI(t)
	kv := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(pub), "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret}
	cfg := e.config(t, append(kv, overrides...)...)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, e.logger(), app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL, ESIBaseURL: esi.srv.URL})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	w := invWorld{world: world{r: r, sso: sso, dc: dc, priv: priv, log: e.log}, esi: esi, conn: pgtest.Connect(t, e.db)}
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES
		($1, 'Tritanium', 'tritanium', 1, 10000, 4), ($2, 'Large Secure Container', 'large secure container', 0, NULL, 2)`, tritaniumType, containerType)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002)`, jitaStation)
	return w
}

func (w invWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w invWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w invWorld) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			logs := w.log.String()
			if len(logs) > 3000 {
				logs = logs[len(logs)-3000:]
			}
			t.Fatalf("timed out waiting for %s\nlog tail:\n%s", what, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// send is a state-changing browser request with the origin and the anti-forgery token.
func (w invWorld) send(t *testing.T, method, path, reqBody string, u user) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, w.url(path), bytes.NewBufferString(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", u.csrf)
	if reqBody != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(u.session)
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body(t, resp)
}

// user is one signed-in browser: a session and its anti-forgery token.
type user struct {
	session   *http.Cookie
	csrf      string
	workspace string
	pilot     ssotest.Claims
}

func (w invWorld) signIn(t *testing.T, c ssotest.Claims) user {
	t.Helper()
	s := w.browserSignIn(t, c)
	status, m := w.me(t, s)
	if status != 200 {
		t.Fatalf("me: %d", status)
	}
	return user{session: s, csrf: m.CSRF, workspace: m.Workspace.ID, pilot: c}
}

// grantAssets plays the whole consent for the assets feature and returns once EVE has answered.
func (w invWorld) grantAssets(t *testing.T, u user) {
	t.Helper()
	status, raw := w.send(t, "POST", "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["assets"]}`, u.pilot.Character), u)
	var started struct {
		URL string `json:"authorize_url"`
	}
	if status != 200 || json.Unmarshal([]byte(raw), &started) != nil || started.URL == "" {
		t.Fatalf("consent start: %d %s", status, raw)
	}
	back := w.atSSO(t, started.URL, u.pilot)
	done := w.do(t, "GET", back, nil, u.session)
	done.Body.Close()
	if done.StatusCode >= 400 {
		t.Fatalf("consent callback: %d", done.StatusCode)
	}
}

type stockLine struct {
	Source      string  `json:"source"`
	CharacterID *string `json:"character_id"`
	LocationID  string  `json:"location_id"`
	LocationLbl *string `json:"location_label"`
	TypeID      uint32  `json:"type_id"`
	TypeName    *string `json:"type_name"`
	Eligible    uint64  `json:"eligible"`
	Assembled   uint64  `json:"assembled"`
	Reserved    uint64  `json:"reserved"`
	Available   uint64  `json:"available"`
	Volume      *string `json:"eligible_volume_micro_m3"`
}

type stockView struct {
	Lines     []stockLine `json:"lines"`
	Snapshots []struct {
		CharacterID string `json:"character_id"`
	} `json:"snapshots"`
	Manual []struct {
		ID       string `json:"id"`
		Quantity uint64 `json:"quantity"`
	} `json:"manual"`
}

func (w invWorld) stock(t *testing.T, u user) stockView {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/stock", nil, u.session)
	raw := body(t, resp)
	var v stockView
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("stock: %d %s", resp.StatusCode, raw)
	}
	return v
}

// line is the first line of that source and type.
func (v stockView) line(source string, typ uint32) (stockLine, bool) {
	for _, l := range v.Lines {
		if l.Source == source && l.TypeID == typ {
			return l, true
		}
	}
	return stockLine{}, false
}

func (w invWorld) inventoryRows(t *testing.T, ws string) int {
	t.Helper()
	n := 0
	for _, tbl := range []string{"inventory_snapshots", "inventory_manual_stock", "inventory_aliases", "inventory_floors", "inventory_reservations"} {
		n += w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", ws)
	}
	return n
}

func TestAConsentedCharactersAssetsReachTheStockOverviewAndTwoWorkspacesNeverMix(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000001, "Alpha"))
	b := w.signIn(t, pilot(90000002, "Bravo"))
	w.esi.set(90000001, assetsOfA())
	w.esi.set(90000002, assetsOfB())

	// The offer exists because inventory is on.
	if raw := body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session)); !strings.Contains(raw, `"assets"`) || !strings.Contains(raw, "esi-assets.read_assets.v1") {
		t.Fatalf("the assets permission is not offered: %s", raw)
	}
	w.grantAssets(t, a)
	w.grantAssets(t, b)

	// The consent wrote one recurring sync per grant; nothing was fetched by hand.
	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE starts_with(schedule_key, 'grants-sync:') AND schedule_key LIKE '%:assets' AND interval_ms = 3600000`); n != 2 {
		t.Fatalf("%d hourly asset schedules, want 2", n)
	}

	w.waitFor(t, "both characters' assets in the stock overview", func() bool {
		la, okA := w.stock(t, a).line("character", tritaniumType)
		lb, okB := w.stock(t, b).line("character", tritaniumType)
		return okA && okB && la.Eligible == 5000 && lb.Eligible == 42
	})
	va, vb := w.stock(t, a), w.stock(t, b)
	la, _ := va.line("character", tritaniumType)
	if la.LocationID != fmt.Sprint(jitaStation) || la.TypeName == nil || *la.TypeName != "Tritanium" || la.LocationLbl == nil || *la.LocationLbl != "Jita IV - Moon 4" ||
		la.Volume == nil || *la.Volume != "50000000" || la.CharacterID == nil || *la.CharacterID != "90000001" {
		t.Fatalf("line of A: %+v", la)
	}
	// The container is assembled stock, not available stock.
	if c, ok := va.line("character", containerType); !ok || c.Eligible != 0 || c.Assembled != 1 {
		t.Fatalf("container line: %+v %v", c, ok)
	}
	if len(va.Snapshots) != 1 || va.Snapshots[0].CharacterID != "90000001" || len(vb.Snapshots) != 1 || vb.Snapshots[0].CharacterID != "90000002" {
		t.Fatalf("snapshots: %+v %+v", va.Snapshots, vb.Snapshots)
	}
	for _, l := range vb.Lines {
		if l.CharacterID != nil && *l.CharacterID == "90000001" {
			t.Fatalf("workspace B sees a character of workspace A: %+v", l)
		}
	}
	// ESI saw a bearer token, and the token never reached the log.
	tokens := w.esi.tokens()
	if len(tokens) == 0 {
		t.Fatal("ESI saw no request")
	}
	for _, bearer := range tokens {
		if tok := strings.TrimPrefix(bearer, "Bearer "); len(tok) < 8 || strings.Contains(w.log.String(), tok) {
			t.Fatalf("token missing or leaked into the log (%d chars)", len(tok))
		}
	}

	// A manual entry is its own line and adds to nothing else.
	status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":10}`, jitaStation, tritaniumType), a)
	if status != 200 {
		t.Fatalf("add manual: %d %s", status, raw)
	}
	if v := w.stock(t, a); len(v.Manual) != 1 || v.Manual[0].Quantity != 10 {
		t.Fatalf("manual after add: %+v", v.Manual)
	}
	if v := w.stock(t, b); len(v.Manual) != 0 {
		t.Fatalf("B sees A's manual stock: %+v", v.Manual)
	}

	// A hold made through the capability the reservation consumers will get shows in the overview.
	group := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(90000001)), LocationID: jitaStation, TypeID: tritaniumType}
	stock := w.r.Stock()
	if stock == nil {
		t.Fatal("the reservation service is not wired")
	}
	if _, err := stock.Allocator.Allocate(context.Background(), actors.For(t, a.workspace), "trip-1", []logapp.Line{{ID: "l1", Source: group, Quantity: 1200}}); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if l, _ := w.stock(t, a).line("character", tritaniumType); l.Reserved != 1200 || l.Available != 3800 {
		t.Fatalf("after the hold: %+v", l)
	}
	if l, _ := w.stock(t, b).line("character", tritaniumType); l.Reserved != 0 || l.Available != 42 {
		t.Fatalf("a hold of A changed B: %+v", l)
	}
}

func TestDisconnectingTheGrantRemovesImportedStockButNotManualStockOrAnotherWorkspace(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000011, "Alpha"))
	b := w.signIn(t, pilot(90000012, "Bravo"))
	w.esi.set(90000011, assetsOfA())
	w.esi.set(90000012, assetsOfB())
	w.grantAssets(t, a)
	w.grantAssets(t, b)
	w.waitFor(t, "both snapshots", func() bool {
		return len(w.stock(t, a).Snapshots) == 1 && len(w.stock(t, b).Snapshots) == 1
	})
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":7}`, jitaStation, tritaniumType), a); status != 200 {
		t.Fatalf("add manual: %d %s", status, raw)
	}

	var grants struct {
		Grants []struct {
			ID string `json:"id"`
		} `json:"grants"`
	}
	if err := json.Unmarshal([]byte(body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session))), &grants); err != nil || len(grants.Grants) != 1 {
		t.Fatalf("grants of A: %+v %v", grants, err)
	}
	if status, raw := w.send(t, "DELETE", "/api/v1/grants/"+grants.Grants[0].ID, "", a); status != 204 {
		t.Fatalf("disconnect: %d %s", status, raw)
	}

	va := w.stock(t, a)
	if len(va.Snapshots) != 0 {
		t.Fatalf("the snapshot of a disconnected character stayed: %+v", va.Snapshots)
	}
	for _, l := range va.Lines {
		if l.Source == "character" {
			t.Fatalf("imported stock stayed after the disconnect: %+v", l)
		}
	}
	if len(va.Manual) != 1 {
		t.Fatalf("manual stock must survive a disconnect: %+v", va.Manual)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE starts_with(schedule_key, 'grants-sync:')`); n != 1 {
		t.Fatalf("%d sync schedules left, want only B's", n)
	}
	if l, ok := w.stock(t, b).line("character", tritaniumType); !ok || l.Eligible != 42 {
		t.Fatalf("B lost stock when A disconnected: %+v %v", l, ok)
	}
}

func TestDeletingAnAccountRemovesAllItsInventoryAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000021, "Alpha"))
	b := w.signIn(t, pilot(90000022, "Bravo"))
	w.esi.set(90000021, assetsOfA())
	w.esi.set(90000022, assetsOfB())
	w.grantAssets(t, a)
	w.grantAssets(t, b)
	w.waitFor(t, "both snapshots", func() bool {
		return len(w.stock(t, a).Snapshots) == 1 && len(w.stock(t, b).Snapshots) == 1
	})
	// Every kind of inventory row, in both workspaces.
	for _, u := range []user{a, b} {
		if status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":3}`, jitaStation, tritaniumType), u); status != 200 {
			t.Fatalf("manual: %d %s", status, raw)
		}
		if status, raw := w.send(t, "PUT", fmt.Sprintf("/api/v1/stock/aliases/%d", jitaStation), `{"alias":"Home"}`, u); status != 204 {
			t.Fatalf("alias: %d %s", status, raw)
		}
		if status, raw := w.send(t, "PUT", fmt.Sprintf("/api/v1/stock/floors/%d", tritaniumType), `{"quantity":5}`, u); status != 204 {
			t.Fatalf("floor: %d %s", status, raw)
		}
		g := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(u.pilot.Character)), LocationID: jitaStation, TypeID: tritaniumType}
		if _, err := w.r.Stock().Allocator.Allocate(context.Background(), actors.For(t, u.workspace), "trip", []logapp.Line{{ID: "l", Source: g, Quantity: 2}}); err != nil {
			t.Fatalf("allocate: %v", err)
		}
	}
	beforeB := w.inventoryRows(t, b.workspace)
	if w.inventoryRows(t, a.workspace) < 5 || beforeB < 5 {
		t.Fatalf("setup: rows A=%d B=%d, want every table filled", w.inventoryRows(t, a.workspace), beforeB)
	}
	groupsB := w.count(t, `SELECT COUNT(*) FROM inventory_groups g JOIN inventory_snapshots s USING (snapshot_id) WHERE s.workspace_id = $1`, b.workspace)

	// A deletes the account from Discord.
	w.discordLink(t, "2001", a.pilot)
	yes, _ := w.ask(t, "2001", "eve-delete-account")
	if text := w.press(t, "2001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}

	if n := w.inventoryRows(t, a.workspace); n != 0 {
		t.Fatalf("%d inventory rows of the deleted workspace remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_groups g WHERE NOT EXISTS (SELECT 1 FROM inventory_snapshots s WHERE s.snapshot_id = g.snapshot_id)`); n != 0 {
		t.Fatalf("%d orphan group rows", n)
	}
	if got := w.inventoryRows(t, b.workspace); got != beforeB {
		t.Fatalf("workspace B has %d inventory rows, had %d", got, beforeB)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM inventory_groups g JOIN inventory_snapshots s USING (snapshot_id) WHERE s.workspace_id = $1`, b.workspace); got != groupsB {
		t.Fatalf("workspace B has %d groups, had %d", got, groupsB)
	}
	if l, ok := w.stock(t, b).line("character", tritaniumType); !ok || l.Eligible != 42 || l.Reserved != 2 {
		t.Fatalf("B's stock after A's deletion: %+v %v", l, ok)
	}
}

// Unlinking a character removes what belonged to it: its snapshots and its holds. Manual stock,
// aliases and floors are the workspace's own and stay. The foreign-key cascade does not cover this
// path, so only the removal hook can make it pass.
func TestUnlinkingACharacterRemovesItsSnapshotsAndHoldsButKeepsManualStock(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000051, "Alpha"))
	w.esi.set(90000051, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":4}`, jitaStation, tritaniumType), a); status != 200 {
		t.Fatalf("manual: %d %s", status, raw)
	}
	g := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(90000051)), LocationID: jitaStation, TypeID: tritaniumType}
	if _, err := w.r.Stock().Allocator.Allocate(context.Background(), actors.For(t, a.workspace), "trip", []logapp.Line{{ID: "l", Source: g, Quantity: 10}}); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); n != 1 {
		t.Fatalf("setup: %d holds", n)
	}

	w.discordLink(t, "2003", a.pilot)
	yes, _ := w.ask(t, "2003", "eve-logout")
	w.press(t, "2003", yes)

	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d holds of the unlinked character remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_snapshots WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d snapshots of the unlinked character remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_manual_stock WHERE workspace_id = $1`, a.workspace); n != 1 {
		t.Fatalf("manual stock must stay: %d", n)
	}
}

// Every envelope the real flow writes, including the recurring sync the consent scheduled, matches
// the frozen contract of its job type.
func TestEveryEnvelopeTheInventoryFlowWritesMatchesItsContract(t *testing.T) {
	w := newInvWorld(t)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	a := w.signIn(t, pilot(90000031, "Alpha"))
	w.esi.set(90000031, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	w.waitFor(t, "the flow to settle", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE status = 'pending'`) == 0
	})
	rows, err := w.conn.Query(context.Background(), `SELECT event_type, envelope FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var typ, env string
		if err := rows.Scan(&typ, &env); err != nil {
			t.Fatal(err)
		}
		var head struct {
			JobType string `json:"job_type"`
		}
		_ = json.Unmarshal([]byte(env), &head)
		seen[typ+"/"+head.JobType]++
		if err := reg.Validate([]byte(env)); err != nil {
			t.Errorf("%s envelope breaks its contract: %v\n%s", typ, err, env)
		}
	}
	if seen["ScheduledJobDue/grants.sync"] == 0 {
		t.Errorf("the flow wrote no grants.sync envelope, so its contract was not checked: %v", seen)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
}

func TestWithInventorySwitchedOffThereAreNoStockRoutesNoOfferAndDeletionStillClearsStockRows(t *testing.T) {
	w := newInvWorld(t, "INVENTORY__ENABLED", "false")
	a := w.signIn(t, pilot(90000041, "Alpha"))
	b := w.signIn(t, pilot(90000042, "Bravo"))
	if resp := w.do(t, "GET", "/api/v1/stock", nil, a.session); resp.StatusCode != 404 {
		t.Fatalf("stock with the module off: %d", resp.StatusCode)
	}
	if raw := body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session)); strings.Contains(raw, "assets") {
		t.Fatalf("an assets permission is offered with inventory off: %s", raw)
	}
	if status, _ := w.send(t, "POST", "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["assets"]}`, a.pilot.Character), a); status < 400 {
		t.Fatalf("consent for an unoffered feature: %d", status)
	}
	if _, m := w.me(t, a.session); m.Modules["inventory"] {
		t.Fatalf("the shell is told inventory is on: %v", m.Modules)
	}

	// Rows left from an earlier run with the module on still go when the account is deleted.
	for _, u := range []user{a, b} {
		w.sql(t, `INSERT INTO inventory_manual_stock (stock_id, workspace_id, location_id, type_id, quantity, author, created_at, updated_at, version)
			VALUES ($1, $1, $2, $3, 9, 'web', 1, 1, 1)`, u.workspace, jitaStation, tritaniumType)
		w.sql(t, `INSERT INTO inventory_snapshots (workspace_id, character_id, committed_at, skipped_invalid, is_current) VALUES ($1, $2, 1, 0, 1)`, u.workspace, int64(u.pilot.Character))
	}
	w.discordLink(t, "2002", a.pilot)
	yes, _ := w.ask(t, "2002", "eve-delete-account")
	if text := w.press(t, "2002", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := w.inventoryRows(t, a.workspace); n != 0 {
		t.Fatalf("%d inventory rows of the deleted workspace remain with the module off", n)
	}
	if n := w.inventoryRows(t, b.workspace); n != 2 {
		t.Fatalf("workspace B has %d inventory rows, want 2", n)
	}
}

func TestTheReservationsSwitchStopsNewHoldsAndTellsTheBrowser(t *testing.T) {
	w := newInvWorld(t, "INVENTORY__RESERVATIONS_ENABLED", "false")
	a := w.signIn(t, pilot(90000061, "Alpha"))
	w.esi.set(90000061, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	var v struct {
		Enabled bool `json:"reservations_enabled"`
	}
	if err := json.Unmarshal([]byte(body(t, w.do(t, "GET", "/api/v1/stock", nil, a.session))), &v); err != nil || v.Enabled {
		t.Fatalf("reservations_enabled = %v %v, want false", v.Enabled, err)
	}
	g := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(90000061)), LocationID: jitaStation, TypeID: tritaniumType}
	if _, err := w.r.Stock().Allocator.Allocate(context.Background(), actors.For(t, a.workspace), "trip", []logapp.Line{{ID: "l", Source: g, Quantity: 1}}); err == nil {
		t.Fatal("a new hold was made with reservations switched off")
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations`); n != 0 {
		t.Fatalf("%d holds written", n)
	}
}

func TestInventoryWithoutGrantsServesStockBehindASession(t *testing.T) {
	w := newInvWorld(t, "GRANTS__ENABLED", "false")
	if resp := w.do(t, "GET", "/api/v1/stock", nil); resp.StatusCode != 401 {
		t.Fatalf("stock without a session: %d", resp.StatusCode)
	}
	a := w.signIn(t, pilot(90000071, "Alpha"))
	if v := w.stock(t, a); len(v.Lines) != 0 || len(v.Snapshots) != 0 {
		t.Fatalf("a new workspace has stock: %+v", v)
	}
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":12}`, jitaStation, tritaniumType), a); status != 200 {
		t.Fatalf("manual stock needs no grant: %d %s", status, raw)
	}
	if l, ok := w.stock(t, a).line("manual", tritaniumType); !ok || l.Eligible != 12 {
		t.Fatalf("manual line: %+v %v", l, ok)
	}
	if resp := w.do(t, "GET", "/api/v1/grants", nil, a.session); resp.StatusCode != 404 {
		t.Fatalf("grants routes with grants off: %d", resp.StatusCode)
	}
}

func TestUnlinkingACharacterClearsItsStockEvenWithInventorySwitchedOff(t *testing.T) {
	w := newInvWorld(t, "INVENTORY__ENABLED", "false")
	a := w.signIn(t, pilot(90000081, "Alpha"))
	w.sql(t, `INSERT INTO inventory_snapshots (workspace_id, character_id, committed_at, skipped_invalid, is_current) VALUES ($1, $2, 1, 0, 1)`, a.workspace, int64(a.pilot.Character))
	w.sql(t, `INSERT INTO inventory_reservations (reservation_id, workspace_id, idempotency_key, request_digest, owner_ref, source_character_id, location_id, type_id, quantity, state, created_at, updated_at)
		VALUES ($1, $1, 'k', 'd', 'plan:1', $2, $3, $4, 1, 'active', 1, 1)`, a.workspace, int64(a.pilot.Character), jitaStation, tritaniumType)
	w.sql(t, `INSERT INTO inventory_manual_stock (stock_id, workspace_id, location_id, type_id, quantity, author, created_at, updated_at, version)
		VALUES ($1, $1, $2, $3, 9, 'web', 1, 1, 1)`, a.workspace, jitaStation, tritaniumType)
	w.discordLink(t, "2004", a.pilot)
	yes, _ := w.ask(t, "2004", "eve-logout")
	w.press(t, "2004", yes)
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d holds remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_snapshots WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d snapshots remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_manual_stock WHERE workspace_id = $1`, a.workspace); n != 1 {
		t.Fatalf("manual stock must stay: %d", n)
	}
}

func TestTheBuildProvidesInventory(t *testing.T) {
	e := setup(t)
	cfg := e.config(t, "WEB__ENABLED", "true", "INVENTORY__ENABLED", "true")
	if missing := app.Unsupported(cfg); len(missing) != 0 {
		t.Fatalf("unsupported: %v", missing)
	}
}
