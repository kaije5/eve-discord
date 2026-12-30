package app_test

// The contracts module through the real process: consent in the browser, the recurring grants.sync
// jobs, the real inventory module for stock and reconciliation, the real market collector and depth
// reader for appraisal, the reminder tick, and the deletion of a whole account. A fake EVE single
// sign-on and a fake ESI stand in for the outside world. No sleeps: the tests move a manual clock
// and wait for work the background loops do.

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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	conA        = 91000001
	conB        = 91000002
	conStranger = 91000555
	conCounter  = 91000999 // the other party of most contracts
	conAmarr    = 60008494 // a station the static data does not know
	conAcceptor = 91000777
	conRival    = 91000888
)

// conESI serves what the module reads for each character: the contract list, the items of single
// contracts, the asset list, and the Forge order book for Tritanium. Contract times are offsets
// from base, the time the fake was made.
type conESI struct {
	srv  *httptest.Server
	now  func() time.Time
	base time.Time

	mu      sync.Mutex
	lists   map[uint64]string
	items   map[uint64]map[uint64]string // character -> contract -> item list; absent means hidden
	assets  map[uint64]string
	bearers []string
	orders  int
	listed  int // contract list requests
}

var (
	conListPath   = regexp.MustCompile(`^/characters/(\d+)/contracts$`)
	conItemsPath  = regexp.MustCompile(`^/characters/(\d+)/contracts/(\d+)/items$`)
	conAssetsPath = regexp.MustCompile(`^/characters/(\d+)/assets$`)
)

func newConESI(t *testing.T, now func() time.Time) *conESI {
	t.Helper()
	f := &conESI{now: now, base: now().UTC(), lists: map[uint64]string{}, items: map[uint64]map[uint64]string{}, assets: map[uint64]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *conESI) setList(ch uint64, contracts ...conContract) {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := make([]string, len(contracts))
	for i, c := range contracts {
		parts[i] = c.json(f.base)
	}
	f.lists[ch] = "[" + strings.Join(parts, ",") + "]"
}

func (f *conESI) setItems(ch, contract uint64, items ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.items[ch] == nil {
		f.items[ch] = map[uint64]string{}
	}
	f.items[ch][contract] = "[" + strings.Join(items, ",") + "]"
}

func (f *conESI) setAssets(ch uint64, list string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assets[ch] = list
}

func (f *conESI) listRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed
}

func (f *conESI) tokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bearers...)
}

func conOrder(n int, buy bool, price string, volume int) string {
	return fmt.Sprintf(`{"duration":90,"is_buy_order":%t,"issued":"2026-12-29T10:00:00Z","location_id":%d,"min_volume":1,"order_id":%d,"price":%s,"range":"region","system_id":30000142,"type_id":%d,"volume_remain":%d,"volume_total":%d}`,
		buy, jitaStation, n, price, tritaniumType, volume, volume)
}

func (f *conESI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now().UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Pages", "1")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(5*time.Minute).Format(http.TimeFormat))
	path := r.URL.Path
	if strings.HasPrefix(path, fmt.Sprintf("/markets/%d/", forgeRegion)) {
		switch {
		case strings.HasPrefix(path, fmt.Sprintf("/markets/%d/orders", forgeRegion)):
			f.orders++
			// Two bid levels of 1,000 and two ask levels of 1,000: a book 2,000 deep per side.
			fmt.Fprintf(w, "[%s,%s,%s,%s]", conOrder(1, false, "6.00", 1000), conOrder(2, false, "7.00", 1000),
				conOrder(3, true, "5.00", 1000), conOrder(4, true, "4.00", 1000))
		case strings.HasPrefix(path, fmt.Sprintf("/markets/%d/history", forgeRegion)):
			var days []string
			for k := 1; k <= 10; k++ {
				days = append(days, fmt.Sprintf(`{"average":5.00,"date":%q,"highest":6.00,"lowest":4.00,"order_count":50,"volume":1000}`, now.AddDate(0, 0, -k).Format("2006-01-02")))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(days, ","))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	auth := r.Header.Get("Authorization")
	f.bearers = append(f.bearers, auth)
	if !strings.HasPrefix(auth, "Bearer ") || len(auth) < 12 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if m := conListPath.FindStringSubmatch(path); m != nil {
		ch, _ := strconv.ParseUint(m[1], 10, 64)
		f.listed++
		list, ok := f.lists[ch]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, list)
		return
	}
	if m := conItemsPath.FindStringSubmatch(path); m != nil {
		ch, _ := strconv.ParseUint(m[1], 10, 64)
		c, _ := strconv.ParseUint(m[2], 10, 64)
		list, ok := f.items[ch][c]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, list)
		return
	}
	if m := conAssetsPath.FindStringSubmatch(path); m != nil {
		ch, _ := strconv.ParseUint(m[1], 10, 64)
		list, ok := f.assets[ch]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, list)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// conContract is one entry of a contract list. Times are offsets from the fake's base time.
type conContract struct {
	ID         uint64
	Kind       string
	Status     string
	Issuer     uint64
	Assignee   uint64
	Acceptor   uint64
	Corp       bool
	Start, End uint64
	Price      string // ISK as ESI writes it
	Reward     string
	Collateral string
	Volume     string
	Days       int
	Title      string
	Issued     time.Duration
	Expires    time.Duration
	Accepted   *time.Duration
	Completed  *time.Duration
}

func (c conContract) json(base time.Time) string {
	at := func(d time.Duration) string { return base.Add(d).Format("2006-01-02T15:04:05Z") }
	money := func(s string) string {
		if s == "" {
			return "0"
		}
		return s
	}
	parts := []string{
		fmt.Sprintf(`"contract_id":%d`, c.ID), fmt.Sprintf(`"type":%q`, c.Kind), fmt.Sprintf(`"status":%q`, c.Status),
		fmt.Sprintf(`"issuer_id":%d`, c.Issuer), `"issuer_corporation_id":98000001`,
		fmt.Sprintf(`"assignee_id":%d`, c.Assignee), fmt.Sprintf(`"acceptor_id":%d`, c.Acceptor),
		fmt.Sprintf(`"for_corporation":%t`, c.Corp), `"availability":"personal"`,
		fmt.Sprintf(`"price":%s`, money(c.Price)), fmt.Sprintf(`"reward":%s`, money(c.Reward)), fmt.Sprintf(`"collateral":%s`, money(c.Collateral)),
		fmt.Sprintf(`"title":%q`, c.Title), fmt.Sprintf(`"date_issued":%q`, at(c.Issued)), fmt.Sprintf(`"date_expired":%q`, at(c.Expires)),
	}
	if c.Start != 0 {
		parts = append(parts, fmt.Sprintf(`"start_location_id":%d`, c.Start))
	}
	if c.End != 0 {
		parts = append(parts, fmt.Sprintf(`"end_location_id":%d`, c.End))
	}
	if c.Volume != "" {
		parts = append(parts, fmt.Sprintf(`"volume":%s`, c.Volume))
	}
	if c.Days != 0 {
		parts = append(parts, fmt.Sprintf(`"days_to_complete":%d`, c.Days))
	}
	if c.Accepted != nil {
		parts = append(parts, fmt.Sprintf(`"date_accepted":%q`, at(*c.Accepted)))
	}
	if c.Completed != nil {
		parts = append(parts, fmt.Sprintf(`"date_completed":%q`, at(*c.Completed)))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func conItem(record uint64, typ uint32, qty uint64, included bool) string {
	return fmt.Sprintf(`{"record_id":%d,"type_id":%d,"quantity":%d,"is_included":%t,"is_singleton":false}`, record, typ, qty, included)
}

func conDur(d time.Duration) *time.Duration { return &d }

// conStory is character A's contracts. The story changes them in steps: the acceptor of 1002 and
// the state of 1001 and 1005 are parameters.
type conStory struct {
	exchanges string
	state1002 string // outstanding or in_progress
	acceptor  uint64
	done1005  bool
}

func (s conStory) contracts() []conContract {
	c1002 := conContract{ID: 1002, Kind: "courier", Status: "outstanding", Issuer: conA, Start: jitaStation, End: conAmarr, Reward: "5000000.00",
		Collateral: "20000000.00", Volume: "12000.5", Days: 7, Title: "Haul", Issued: -2 * time.Hour, Expires: 120 * time.Hour}
	if s.state1002 == "in_progress" {
		c1002.Status, c1002.Acceptor, c1002.Days, c1002.Accepted = "in_progress", s.acceptor, 3, conDur(time.Hour)
	}
	c1005 := conContract{ID: 1005, Kind: "courier", Status: "outstanding", Issuer: conA, Start: jitaStation, End: conAmarr, Reward: "100000.00",
		Volume: "1000", Days: 3, Title: "Small haul", Issued: -time.Hour, Expires: 26 * time.Hour}
	if s.done1005 {
		c1005.Status, c1005.Acceptor, c1005.Accepted, c1005.Completed = "finished", conCounter, conDur(2*time.Hour), conDur(3*time.Hour)
	}
	return []conContract{
		{ID: 1001, Kind: "item_exchange", Status: s.exchanges, Issuer: conA, Start: jitaStation, Price: "1000.00", Title: "Trit swap", Issued: -time.Hour, Expires: 72 * time.Hour},
		c1002,
		{ID: 1003, Kind: "courier", Status: "outstanding", Issuer: conCounter, Assignee: conA, Start: jitaStation, End: conAmarr,
			Reward: "1000000.00", Volume: "500", Days: 3, Title: "Haul for me", Issued: -time.Hour, Expires: 20 * time.Hour},
		{ID: 1004, Kind: "item_exchange", Status: "finished", Issuer: conCounter, Acceptor: conA, Start: jitaStation, Price: "2000.00", Title: "Bought Trit",
			Issued: -4 * time.Hour, Expires: 24 * time.Hour, Accepted: conDur(-3 * time.Hour), Completed: conDur(-2 * time.Hour)},
		c1005,
		{ID: 1006, Kind: "item_exchange", Status: "outstanding", Issuer: conA, Start: jitaStation, Title: "Hidden items", Issued: -time.Hour, Expires: 96 * time.Hour},
		// 1009 asks the assignee (A) for 700 Tritanium: the one contract that needs stock.
		{ID: 1009, Kind: "item_exchange", Status: s.exchanges, Issuer: conCounter, Assignee: conA, Start: jitaStation, Title: "Send Trit", Issued: -time.Hour, Expires: 150 * time.Hour},
		{ID: 1007, Kind: "item_exchange", Status: "outstanding", Issuer: conA, Corp: true, Start: jitaStation, Title: "Corp business", Issued: -time.Hour, Expires: 96 * time.Hour},
		{ID: 1008, Kind: "item_exchange", Status: "outstanding", Issuer: conStranger, Assignee: conStranger + 1, Start: jitaStation, Title: "Not mine", Issued: -time.Hour, Expires: 96 * time.Hour},
	}
}

// conScene publishes the story's first state.
func conScene(f *conESI) {
	f.setList(conA, conStory{exchanges: "outstanding", state1002: "outstanding"}.contracts()...)
	// 1001: the issuer asks 3,000 Tritanium (the book is 2,000 deep) and gives 500.
	f.setItems(conA, 1001, conItem(1, tritaniumType, 3000, false), conItem(2, tritaniumType, 500, true))
	f.setItems(conA, 1004, conItem(1, tritaniumType, 100, true))
	f.setItems(conA, 1009, conItem(1, tritaniumType, 700, false))
	// 1006 has no entry: ESI answers 404, the items are hidden.
	f.setAssets(conA, "["+asset(10, tritaniumType, 5000, jitaStation, "station", "Hangar", false)+"]")
}

// conSceneFor gives a character an open exchange, an accepted courier (with evidence) and a
// finished exchange to review.
func conSceneFor(f *conESI, ch uint64) {
	f.setList(ch,
		conContract{ID: 2001, Kind: "item_exchange", Status: "outstanding", Issuer: ch, Start: jitaStation, Price: "10.00", Title: "Open", Issued: -time.Hour, Expires: 72 * time.Hour},
		conContract{ID: 2002, Kind: "courier", Status: "in_progress", Issuer: ch, Acceptor: conCounter, Start: jitaStation, End: conAmarr, Reward: "10.00", Volume: "10", Days: 3,
			Title: "Hauling", Issued: -2 * time.Hour, Expires: 72 * time.Hour, Accepted: conDur(-time.Hour)},
		conContract{ID: 2003, Kind: "item_exchange", Status: "finished", Issuer: conCounter, Acceptor: ch, Start: jitaStation, Price: "5.00", Title: "Done",
			Issued: -4 * time.Hour, Expires: 24 * time.Hour, Accepted: conDur(-3 * time.Hour), Completed: conDur(-2 * time.Hour)})
	f.setItems(ch, 2001, conItem(1, tritaniumType, 300, true))
	f.setItems(ch, 2003, conItem(1, tritaniumType, 20, true))
}

type conWorld struct {
	world
	e    env
	clk  *clock.Manual // nil under the system clock
	esi  *conESI
	dm   *dmDiscord
	conn *pgx.Conn
	seq  int
}

// conDiscord answers command registration like Discord and hands private messages to the
// recording fake.
func conDiscord(t *testing.T, dm *dmDiscord) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		dm.srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newConWorld starts the application with the web, grants, inventory and contracts on unless
// overridden. A manual clock starts at start0 and the app talks to a Discord that records private
// messages; with the system clock the Discord side is the signing world of the account tests, so
// an account can be deleted from Discord.
func newConWorld(t *testing.T, manual bool, overrides ...string) *conWorld {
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
	w := &conWorld{e: e, dm: newDMDiscord(t), conn: pgtest.Connect(t, e.db)}
	var clk clock.Clock = clock.System{}
	now := func() time.Time { return time.Now() }
	if manual {
		w.clk = clock.NewManual(start0)
		clk = w.clk
		now = func() time.Time { return time.UnixMilli(int64(w.clk.Now())) }
	}
	w.esi = newConESI(t, now)
	sso := ssotest.New(t, clk)
	fd := newFakeDiscord(t)
	kv := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true", "CONTRACTS__ENABLED", "true",
		"EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret, "DISCORD__PUBLIC_KEY", hex.EncodeToString(pub),
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50"}
	discordURL := fd.srv.URL
	if manual {
		discordURL = conDiscord(t, w.dm).URL
	}
	cfg := e.config(t, append(kv, overrides...)...)
	ctx, cancel := context.WithCancel(context.Background())
	opts := app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: discordURL, ESIBaseURL: w.esi.srv.URL}
	if manual {
		opts.Clock = w.clk
	}
	r, err := app.StartWith(ctx, cfg, e.logger(), opts)
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	w.world = world{r: r, sso: sso, dc: fd, priv: priv, log: e.log}
	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, 'The Forge', 'the forge')`, forgeRegion)
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES ($1, 'Tritanium', 'tritanium', 1, 10000, 4)`, tritaniumType)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', $2)`, jitaStation, forgeRegion)
	return w
}

func (w *conWorld) now() clock.Millis {
	if w.clk != nil {
		return w.clk.Now()
	}
	return clock.System{}.Now()
}

func (w *conWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *conWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *conWorld) eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			logs := w.e.log.String()
			if len(logs) > 3000 {
				logs = logs[len(logs)-3000:]
			}
			t.Fatalf("timed out waiting for %s\nlog tail:\n%s", what, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// conUser is one signed-in browser.
type conUser struct {
	session   *http.Cookie
	csrf      string
	workspace string
	pilot     ssotest.Claims
}

func (w *conWorld) signIn(t *testing.T, c ssotest.Claims) conUser {
	t.Helper()
	s := w.browserSignIn(t, c)
	status, m := w.me(t, s)
	if status != 200 {
		t.Fatalf("me: %d", status)
	}
	return conUser{session: s, csrf: m.CSRF, workspace: m.Workspace.ID, pilot: c}
}

func (w *conWorld) send(t *testing.T, method, path, payload string, u conUser) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, w.url(path), bytes.NewBufferString(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", u.csrf)
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.AddCookie(u.session)
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body(t, resp)
}

// grant plays the whole consent for the given features and returns once EVE has answered.
func (w *conWorld) grant(t *testing.T, u conUser, features ...string) {
	t.Helper()
	quoted := make([]string, len(features))
	for i, f := range features {
		quoted[i] = strconv.Quote(f)
	}
	status, raw := w.send(t, "POST", "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":[%s]}`, u.pilot.Character, strings.Join(quoted, ",")), u)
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

// discordUser links a Discord user, with consent for private messages, to a workspace.
func (w *conWorld) discordUser(t *testing.T, discord int64, workspace string) {
	t.Helper()
	w.sql(t, `INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) VALUES ($1, $2, 1, $3)`,
		discord, workspace, int64(start0))
}

// advanceAndSync moves the manual clock and waits until the contracts source of the character
// committed a read made at or after the new time. A contracts schedule fires every 15 minutes, so
// the clock must move at least 17 minutes (a tenth of spread) for a read to happen.
func (w *conWorld) advanceAndSync(t *testing.T, d time.Duration, character uint64) {
	t.Helper()
	w.clk.Advance(d)
	at := int64(w.clk.Now())
	extra, last := 0, time.Now()
	w.eventually(t, fmt.Sprintf("a contracts read at or after %d", at), func() bool {
		if w.count(t, `SELECT COUNT(*) FROM contracts_sources WHERE character_id = $1 AND committed_at >= $2`, int64(character), at) == 1 {
			return true
		}
		// A periodic sync that was still finishing when the clock moved records a cool-down of
		// half the interval from the later instant and the run due now is skipped, as in the
		// reference. Once nothing is running, the clock moves again, past that cool-down.
		if extra < 3 && time.Since(last) > 3*time.Second && w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'running'`) == 0 {
			extra, last = extra+1, time.Now()
			w.clk.Advance(17 * time.Minute)
			at = int64(w.clk.Now())
		}
		return false
	})
}

func (w *conWorld) ticks(t *testing.T) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'ContractsReminderTick' AND status = 'succeeded'`)
}

// advanceAndTick moves the manual clock and waits for one more reminder tick to finish, with
// nothing still running or queued.
func (w *conWorld) advanceAndTick(t *testing.T, d time.Duration) {
	t.Helper()
	before := w.ticks(t)
	w.clk.Advance(d)
	w.eventually(t, "a reminder tick to finish", func() bool {
		return w.ticks(t) > before &&
			w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE status = 'pending'`) == 0
	})
}

type conItemJSON struct {
	TypeID   uint32 `json:"type_id"`
	Quantity uint64 `json:"quantity"`
	Side     string `json:"side"`
	Kind     string `json:"kind"`
}

type conLineJSON struct {
	TypeID         uint32 `json:"type_id"`
	Quantity       uint64 `json:"quantity"`
	Side           string `json:"side"`
	Status         string `json:"status"`
	PricedQuantity uint64 `json:"priced_quantity"`
	Value          string `json:"value"`
}

type conObligation struct {
	ID         string        `json:"id"`
	Origin     string        `json:"origin"`
	Kind       string        `json:"kind"`
	Role       *string       `json:"role"`
	Phase      string        `json:"phase"`
	Title      string        `json:"title"`
	ContractID *string       `json:"contract_id"`
	IskIn      string        `json:"isk_in"`
	IskOut     string        `json:"isk_out"`
	Collateral string        `json:"collateral"`
	Volume     *string       `json:"volume_micro_m3"`
	ItemsState string        `json:"items_state"`
	Items      []conItemJSON `json:"items"`
	Appraisal  *struct {
		Lines              []conLineJSON `json:"lines"`
		ReceiveLiquidation string        `json:"receive_liquidation"`
		GiveReplacement    string        `json:"give_replacement"`
		Complete           bool          `json:"complete"`
		NetEstimate        *string       `json:"net_estimate"`
	} `json:"appraisal"`
	Stock []struct {
		TypeID    uint32  `json:"type_id"`
		Needed    uint64  `json:"needed"`
		Available *uint64 `json:"available"`
	} `json:"stock"`
	Evidence []struct {
		Kind    string `json:"kind"`
		ActorID string `json:"actor_id"`
	} `json:"evidence"`
	EvidenceConflict bool   `json:"evidence_conflict"`
	Vanished         bool   `json:"vanished"`
	Reconciliation   string `json:"reconciliation"`
	Version          uint64 `json:"version"`
}

type conOverview struct {
	Obligations []conObligation `json:"obligations"`
	Sources     []struct {
		CharacterID  string `json:"character_id"`
		SkippedOther uint32 `json:"skipped_other"`
	} `json:"sources"`
	ImportsEnabled   bool `json:"imports_enabled"`
	RemindersEnabled bool `json:"reminders_enabled"`
}

func (w *conWorld) overview(t *testing.T, u conUser) conOverview {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/obligations", nil, u.session)
	raw := body(t, resp)
	var o conOverview
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &o) != nil {
		t.Fatalf("obligations: %d %s", resp.StatusCode, raw)
	}
	return o
}

func (o conOverview) byContract(t *testing.T, contract string) conObligation {
	t.Helper()
	for _, ob := range o.Obligations {
		if ob.ContractID != nil && *ob.ContractID == contract {
			return ob
		}
	}
	t.Fatalf("no obligation for contract %s in %d obligations", contract, len(o.Obligations))
	return conObligation{}
}

func (o conObligation) line(typ uint32, side string) (conLineJSON, bool) {
	if o.Appraisal == nil {
		return conLineJSON{}, false
	}
	for _, l := range o.Appraisal.Lines {
		if l.TypeID == typ && l.Side == side {
			return l, true
		}
	}
	return conLineJSON{}, false
}

func (w *conWorld) holds(t *testing.T, workspace string) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE starts_with(holder, $1)`, "contracts:"+workspace+":")
}

func TestContractsFromBothSidesAppraisedAgainstTheRealMarketRemindOnceAndExpireByTheClock(t *testing.T) {
	w := newConWorld(t, true)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'contracts-reminders' AND enabled = 1`); got != 1 {
		t.Fatalf("the reminder schedule exists %d times after start, want 1", got)
	}
	conScene(w.esi)

	a := w.signIn(t, pilot(conA, "Alpha"))
	w.discordUser(t, 111, a.workspace)
	// The offer exists because contracts and inventory are on.
	if raw := body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session)); !strings.Contains(raw, "esi-contracts.read_character_contracts.v1") {
		t.Fatalf("the contracts permission is not offered: %s", raw)
	}
	w.grant(t, a, "assets", "contracts")
	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%:contracts' AND interval_ms = $1 AND enabled = 1`, int64(15*time.Minute/time.Millisecond)); n != 1 {
		t.Fatalf("the consent wrote %d contracts sync schedules, want 1", n)
	}
	if o := w.overview(t, a); len(o.Obligations) != 0 || !o.ImportsEnabled || !o.RemindersEnabled {
		t.Fatalf("overview before any sync: %+v", o)
	}

	// First read, 17 minutes in.
	w.advanceAndSync(t, 17*time.Minute, conA)
	o := w.overview(t, a)
	if len(o.Obligations) != 7 {
		t.Fatalf("%d obligations, want 7 (the corporation and stranger contracts are not the character's)", len(o.Obligations))
	}
	if len(o.Sources) != 1 || o.Sources[0].CharacterID != strconv.Itoa(conA) || o.Sources[0].SkippedOther != 2 {
		t.Fatalf("sources: %+v", o.Sources)
	}

	// Both perspectives are the character's own: the issuer receives the price and pays the
	// reward, the assignee and the acceptor the other way round.
	issued := o.byContract(t, "1001")
	if issued.Role == nil || *issued.Role != "issuer" || issued.IskIn != "100000" || issued.IskOut != "0" || issued.Phase != "open" || issued.Origin != "esi" {
		t.Fatalf("1001: %+v", issued)
	}
	assigned := o.byContract(t, "1003")
	if assigned.Role == nil || *assigned.Role != "assignee" || assigned.IskIn != "100000000" || assigned.IskOut != "0" {
		t.Fatalf("1003: %+v", assigned)
	}
	bought := o.byContract(t, "1004")
	if bought.Role == nil || *bought.Role != "acceptor" || bought.IskIn != "0" || bought.IskOut != "200000" || bought.Phase != "settled" {
		t.Fatalf("1004: %+v", bought)
	}
	if len(bought.Evidence) != 2 {
		t.Fatalf("1004 evidence: %+v", bought.Evidence)
	}

	// A courier is sealed: its volume and money only, never contents.
	courier := o.byContract(t, "1002")
	if courier.ItemsState != "sealed" || len(courier.Items) != 0 || courier.Volume == nil || *courier.Volume != "12000500000" ||
		courier.IskOut != "500000000" || courier.Collateral != "2000000000" || courier.Appraisal != nil {
		t.Fatalf("1002: %+v", courier)
	}
	// An exchange whose items ESI hides is shown as hidden, not as empty.
	if hidden := o.byContract(t, "1006"); hidden.ItemsState != "hidden" || len(hidden.Items) != 0 {
		t.Fatalf("1006: %+v", hidden)
	}

	// The open exchange holds the Forge market of Tritanium, and the real collector fills it.
	// The hold is published right after the commit, so it is awaited.
	w.eventually(t, "the market hold", func() bool { return w.holds(t, a.workspace) == 1 })
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_demand_holders WHERE holder = $1`, fmt.Sprintf("contracts:%s:%d:%d", a.workspace, forgeRegion, tritaniumType)); n != 1 {
		t.Fatalf("the hold is not named after the workspace, region and type")
	}
	w.eventually(t, "the market collector to store the order book levels", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_data_snapshot_levels`) >= 4
	})
	// Partial depth: 3,000 were asked and the bids are 2,000 deep. Received items are valued at
	// bids, given items at asks, and the estimate is not complete.
	var priced conObligation
	w.eventually(t, "the appraisal to use the stored book", func() bool {
		priced = w.overview(t, a).byContract(t, "1001")
		l, ok := priced.line(tritaniumType, "receive")
		return ok && l.Status != "not_collected"
	})
	recv, _ := priced.line(tritaniumType, "receive")
	if recv.Status != "partial" || recv.Quantity != 3000 || recv.PricedQuantity != 2000 || recv.Value != "900000" {
		t.Fatalf("receive line: %+v", recv)
	}
	give, ok := priced.line(tritaniumType, "give")
	if !ok || give.Status != "priced" || give.PricedQuantity != 500 || give.Value != "300000" {
		t.Fatalf("give line: %+v %v", give, ok)
	}
	if ap := priced.Appraisal; ap.Complete || ap.NetEstimate != nil || ap.ReceiveLiquidation != "900000" || ap.GiveReplacement != "300000" {
		t.Fatalf("appraisal: %+v", ap)
	}

	// Stock comes from the real inventory module once the asset read has happened (the hourly
	// schedule): 500 given, 5,000 on hand.
	w.advanceAndSync(t, 55*time.Minute, conA)
	w.eventually(t, "the asset snapshot", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM inventory_snapshots WHERE workspace_id = $1 AND is_current = 1`, a.workspace) == 1
	})
	// Only a contract that asks the character for items checks stock: the issuer's own items
	// are already given.
	o = w.overview(t, a)
	if st := o.byContract(t, "1009").Stock; len(st) != 1 || st[0].TypeID != tritaniumType || st[0].Needed != 700 || st[0].Available == nil || *st[0].Available != 5000 {
		t.Fatalf("stock checks of 1009: %+v", st)
	}
	if st := o.byContract(t, "1001").Stock; len(st) != 0 {
		t.Fatalf("an issuer's contract checks stock: %+v", st)
	}
	// The settled exchange was read after its completion: it asks for a review, once.
	bought = o.byContract(t, "1004")
	if bought.Reconciliation != "needs_review" {
		t.Fatalf("1004 reconciliation = %q, want needs_review", bought.Reconciliation)
	}
	if status, raw := w.send(t, "POST", "/api/v1/obligations/"+bought.ID+"/acknowledge", fmt.Sprintf(`{"version":%d}`, bought.Version), a); status != 204 {
		t.Fatalf("acknowledge: %d %s", status, raw)
	}
	if got := w.overview(t, a).byContract(t, "1004").Reconciliation; got != "acknowledged" {
		t.Fatalf("1004 after the acknowledgement: %q", got)
	}
	// A stale version is a conflict, never a silent overwrite.
	if status, _ := w.send(t, "POST", "/api/v1/obligations/"+bought.ID+"/acknowledge", fmt.Sprintf(`{"version":%d}`, bought.Version+7), a); status != 409 {
		t.Fatalf("acknowledge with a wrong version: %d, want 409", status)
	}

	// Reminders: nothing is due yet.
	if got := w.dm.total(); got != 0 {
		t.Fatalf("%d messages before any lead window began", got)
	}

	// 1005 (issuer, expires 26 hours after the start) enters its 24 hour window: one reminder,
	// however often the tick runs. 1003 is the assignee's, and never gets one.
	w.advanceAndTick(t, 2*time.Hour)
	w.eventually(t, "the 24h reminder", func() bool { return len(w.dm.to("111")) == 1 })
	w.advanceAndTick(t, 10*time.Minute)
	if got := len(w.dm.to("111")); got != 1 {
		t.Fatalf("messages after another tick = %d, want 1", got)
	}
	if msg := w.dm.to("111")[0].Body; !strings.Contains(msg, "Small haul") || !strings.Contains(msg, "24 hours") {
		t.Fatalf("the reminder is not about 1005: %s", msg)
	}
	w.eventually(t, "the reminder to be recorded as sent", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM contracts_reminders WHERE state = 'sent'`) == 1
	})
	if n := w.count(t, `SELECT COUNT(*) FROM contracts_reminders r JOIN contracts_obligations o USING (obligation_id) WHERE o.contract_id = 1003`); n != 0 {
		t.Fatalf("the assignee's courier has %d reminders", n)
	}

	// ESI now shows the courier 1002 accepted by someone, then by someone else: the evidence
	// contradicts itself and the obligation says so. 1005 is finished, so its 2 hour reminder is
	// never made; 1001 is cancelled, so its market hold is released.
	w.esi.setList(conA, conStory{exchanges: "cancelled", state1002: "in_progress", acceptor: conAcceptor, done1005: true}.contracts()...)
	w.advanceAndSync(t, 17*time.Minute, conA)
	o = w.overview(t, a)
	if c := o.byContract(t, "1002"); c.Phase != "in_progress" || c.EvidenceConflict || len(c.Evidence) != 1 || c.Evidence[0].ActorID != strconv.Itoa(conAcceptor) {
		t.Fatalf("1002 after the acceptance: %+v", c)
	}
	w.esi.setList(conA, conStory{exchanges: "cancelled", state1002: "in_progress", acceptor: conRival, done1005: true}.contracts()...)
	w.advanceAndSync(t, 17*time.Minute, conA)
	o = w.overview(t, a)
	if c := o.byContract(t, "1002"); !c.EvidenceConflict {
		t.Fatalf("1002 after a different acceptor: %+v", c)
	}
	if c := o.byContract(t, "1001"); c.Phase != "closed" {
		t.Fatalf("1001 after the cancellation: %+v", c)
	}
	if c := o.byContract(t, "1005"); c.Phase != "settled" {
		t.Fatalf("1005 after the delivery: %+v", c)
	}
	w.eventually(t, "the hold of the closed exchange to be released", func() bool { return w.holds(t, a.workspace) == 0 })

	// Past the old 2 hour lead of 1005 (a day after the start) nothing more is sent: it is
	// settled. 1003's expiry has passed, and ESI still says "outstanding": the clock decides.
	w.advanceAndTick(t, 21*time.Hour)
	w.advanceAndTick(t, 10*time.Minute)
	if got := len(w.dm.to("111")); got != 1 {
		t.Fatalf("messages in total = %d, want only the 24 hour reminder of 1005", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM contracts_reminders r JOIN contracts_obligations o USING (obligation_id) WHERE o.contract_id = 1005 AND r.threshold_secs = 7200`); n != 0 {
		t.Fatalf("a 2 hour reminder was made for a settled contract")
	}
	// A day of the manual clock outlived the browser session: the same character signs in again
	// and is the same workspace.
	a2 := w.signIn(t, pilot(conA, "Alpha"))
	if a2.workspace != a.workspace {
		t.Fatalf("signing in again gave workspace %s, want %s", a2.workspace, a.workspace)
	}
	if c := w.overview(t, a2).byContract(t, "1003"); c.Phase != "expired" {
		t.Fatalf("1003 after its expiry: phase %q, want expired", c.Phase)
	}

	// The token reached ESI and never the log.
	tokens := w.esi.tokens()
	if len(tokens) == 0 {
		t.Fatal("ESI saw no request")
	}
	for _, bearer := range tokens {
		if tok := strings.TrimPrefix(bearer, "Bearer "); len(tok) < 8 || strings.Contains(w.e.log.String(), tok) {
			t.Fatalf("token missing or leaked into the log (%d chars)", len(tok))
		}
	}

	// Every envelope the flow wrote matches its frozen contract.
	rows, err := w.conn.Query(context.Background(), `SELECT event_type, envelope FROM outbox ORDER BY id`)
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
	for _, typ := range []string{"grants.sync", "ContractsReminderTick"} {
		if seen[typ] == 0 {
			t.Errorf("the flow wrote no %s envelope, so its contract was not checked: %v", typ, seen)
		}
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'contracts-reminders'`); n != 1 {
		t.Errorf("the reminder schedule exists %d times at the end, want 1", n)
	}
}

// conSync writes the outbox row a grants scheduler would write for a source; under the system
// clock a schedule would wait a quarter of an hour.
func (w *conWorld) conSync(t *testing.T, u conUser, source string) {
	t.Helper()
	w.conSyncAt(t, u, source, 0)
}

// conSyncAt is conSync for a grant generation; 0 means the generation the grant is at.
func (w *conWorld) conSyncAt(t *testing.T, u conUser, source string, generation int64) {
	t.Helper()
	var grant string
	var gen int64
	if err := w.conn.QueryRow(context.Background(),
		`SELECT grant_id, generation FROM grants_grants WHERE character_id = $1`, int64(u.pilot.Character)).Scan(&grant, &gen); err != nil {
		t.Fatalf("no grant: %v", err)
	}
	if generation != 0 {
		gen = generation
	}
	w.seq++
	now := w.now()
	env := job.Envelope{
		JobID:          fmt.Sprintf("00000000-0000-4000-8000-%012d", w.seq),
		JobType:        "grants.sync",
		SchemaVersion:  1,
		CreatedAt:      int64(now),
		ScheduledFor:   int64(now),
		CorrelationID:  fmt.Sprintf("11111111-0000-4000-8000-%012d", w.seq),
		IdempotencyKey: fmt.Sprintf("e2e-contracts-sync-%d", w.seq),
		Payload:        json.RawMessage(fmt.Sprintf(`{"grant_id":%q,"source":%q,"expected_generation":%d}`, grant, source, gen)),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, 'grants.sync', $2, $3, $4, 'pending', $5, $5)`, env.JobID, jobs.AuthRefresh.Suffix(), string(raw), env.IdempotencyKey, int64(now))
}

func (w *conWorld) conRows(t *testing.T, workspace string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, tbl := range []string{"contracts_obligations", "contracts_sources", "contracts_reminders"} {
		out[tbl] = w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", workspace)
	}
	for _, tbl := range []string{"contracts_items", "contracts_evidence", "contracts_reviews"} {
		out[tbl] = w.count(t, "SELECT COUNT(*) FROM "+tbl+" c JOIN contracts_obligations o USING (obligation_id) WHERE o.workspace_id = $1", workspace)
	}
	return out
}

func conTotal(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func TestDeletingAnAccountRemovesAllItsContractsDataAndMarketHoldsAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newConWorld(t, false)
	a := w.signIn(t, pilot(conA, "Alpha"))
	b := w.signIn(t, pilot(conB, "Bravo"))
	conSceneFor(w.esi, conA)
	conSceneFor(w.esi, conB)
	w.grant(t, a, "contracts")
	w.grant(t, b, "contracts")
	w.conSync(t, a, "contracts")
	w.conSync(t, b, "contracts")
	w.eventually(t, "both workspaces' contracts to be read", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM contracts_obligations WHERE workspace_id IN ($1, $2)`, a.workspace, b.workspace) == 6
	})
	// A review, a manual entry and a reminder in each workspace: every table of the module.
	for _, u := range []conUser{a, b} {
		ob := w.overview(t, u).byContract(t, "2003")
		if status, raw := w.send(t, "POST", "/api/v1/obligations/"+ob.ID+"/acknowledge", fmt.Sprintf(`{"version":%d}`, ob.Version), u); status != 204 {
			t.Fatalf("acknowledge: %d %s", status, raw)
		}
		if status, raw := w.send(t, "POST", "/api/v1/obligations/manual",
			fmt.Sprintf(`{"kind":"item_exchange","title":"By hand","start_location_id":"%d","items":[{"type_id":%d,"quantity":5,"give":true}]}`, jitaStation, tritaniumType), u); status != 200 && status != 201 {
			t.Fatalf("manual: %d %s", status, raw)
		}
		// Reminders are made by the tick, which runs every five minutes of the real clock; the row
		// a tick would have written is written directly.
		w.sql(t, `INSERT INTO contracts_reminders (reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state, created_at)
			SELECT replace(gen_random_uuid()::text, '-', ''), workspace_id, obligation_id, 4102444800000, 86400, 'pending', 1
			FROM contracts_obligations WHERE workspace_id = $1 AND contract_id = 2001`, u.workspace)
	}
	// Foreign data cannot be seen across workspaces.
	for _, c := range []struct {
		u    conUser
		with string
	}{{a, strconv.Itoa(conA)}, {b, strconv.Itoa(conB)}} {
		o := w.overview(t, c.u)
		if len(o.Sources) != 1 || o.Sources[0].CharacterID != c.with {
			t.Fatalf("sources of %s: %+v", c.with, o.Sources)
		}
		if len(o.Obligations) != 4 {
			t.Fatalf("workspace of %s sees %d obligations, want its own 3 plus one manual", c.with, len(o.Obligations))
		}
	}
	w.eventually(t, "both workspaces to hold the Tritanium market", func() bool { return w.holds(t, a.workspace) == 1 && w.holds(t, b.workspace) == 1 })

	rowsA, rowsB := w.conRows(t, a.workspace), w.conRows(t, b.workspace)
	for tbl, n := range rowsA {
		if n == 0 {
			t.Fatalf("setup: %s has no rows of workspace A (%v)", tbl, rowsA)
		}
	}
	beforeB := conTotal(rowsB)

	// A deletes the account from Discord.
	w.discordLink(t, "3001", a.pilot)
	yes, _ := w.ask(t, "3001", "eve-delete-account")
	if text := w.press(t, "3001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}

	if after := w.conRows(t, a.workspace); conTotal(after) != 0 {
		t.Fatalf("contracts rows of the deleted workspace remain: %v", after)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM contracts_items i WHERE NOT EXISTS (SELECT 1 FROM contracts_obligations o WHERE o.obligation_id = i.obligation_id)`); n != 0 {
		t.Fatalf("%d orphan item rows", n)
	}
	if n := w.holds(t, a.workspace); n != 0 {
		t.Fatalf("%d market holds of the deleted workspace remain", n)
	}
	if got := w.conRows(t, b.workspace); conTotal(got) != beforeB {
		t.Fatalf("workspace B has %v, had %v", got, rowsB)
	}
	if n := w.holds(t, b.workspace); n != 1 {
		t.Fatalf("workspace B has %d holds, want 1", n)
	}
	if o := w.overview(t, b); len(o.Obligations) != 4 {
		t.Fatalf("B sees %d obligations after A's deletion", len(o.Obligations))
	}
}

func TestWithContractsSwitchedOffThereAreNoRoutesNoOfferNoScheduleAndDeletionStillClearsItsRows(t *testing.T) {
	w := newConWorld(t, false, "CONTRACTS__ENABLED", "false")
	a := w.signIn(t, pilot(conA, "Alpha"))
	b := w.signIn(t, pilot(conB, "Bravo"))
	if resp := w.do(t, "GET", "/api/v1/obligations", nil, a.session); resp.StatusCode != 404 {
		t.Fatalf("obligations with the module off: %d", resp.StatusCode)
	}
	if raw := body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session)); strings.Contains(raw, "contracts") {
		t.Fatalf("a contracts permission is offered with the module off: %s", raw)
	}
	if status, _ := w.send(t, "POST", "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["contracts"]}`, a.pilot.Character), a); status < 400 {
		t.Fatalf("consent for an unoffered feature: %d", status)
	}
	if _, m := w.me(t, a.session); m.Modules["contracts"] {
		t.Fatalf("the shell is told contracts is on: %v", m.Modules)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'contracts-reminders'`); n != 0 {
		t.Fatalf("a reminder schedule exists with the module off")
	}

	// A tick that is already queued is accepted and does nothing: no reminders, no holds, no error.
	now := int64(w.now())
	env := job.Envelope{JobID: "00000000-0000-4000-8000-0000000000c1", JobType: "ContractsReminderTick", SchemaVersion: 1, CreatedAt: now, ScheduledFor: now,
		CorrelationID: "11111111-0000-4000-8000-0000000000c1", IdempotencyKey: "e2e-contracts-tick-off", Payload: json.RawMessage(`{}`)}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, 'ContractsReminderTick', $2, $3, $4, 'pending', $5, $5)`, env.JobID, jobs.Maintenance.Suffix(), string(raw), env.IdempotencyKey, now)
	w.eventually(t, "the queued tick to succeed", func() bool { return w.ticks(t) == 1 })

	// Rows left from an earlier run with the module on still go when the account is deleted.
	for _, u := range []conUser{a, b} {
		w.sql(t, `INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, kind, status, title, isk_in, isk_out, collateral, items_state, version, author, created_at, updated_at)
			VALUES ($1, $1, 'manual', 'item_exchange', 'outstanding', 'Left over', 0, 0, 0, 'known', 1, 'web', 1, 1)`, u.workspace)
		w.sql(t, `INSERT INTO contracts_sources (workspace_id, character_id, committed_at) VALUES ($1, $2, 1)`, u.workspace, int64(u.pilot.Character))
	}
	w.discordLink(t, "3002", a.pilot)
	yes, _ := w.ask(t, "3002", "eve-delete-account")
	if text := w.press(t, "3002", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := conTotal(w.conRows(t, a.workspace)); n != 0 {
		t.Fatalf("%d contracts rows of the deleted workspace remain with the module off", n)
	}
	if n := conTotal(w.conRows(t, b.workspace)); n != 2 {
		t.Fatalf("workspace B has %d contracts rows, want 2", n)
	}
}

// grantID is the id of the user's only grant.
func (w *conWorld) grantID(t *testing.T, u conUser) string {
	t.Helper()
	var grants struct {
		Grants []struct {
			ID string `json:"id"`
		} `json:"grants"`
	}
	if err := json.Unmarshal([]byte(body(t, w.do(t, "GET", "/api/v1/grants", nil, u.session))), &grants); err != nil || len(grants.Grants) != 1 {
		t.Fatalf("grants: %+v %v", grants, err)
	}
	return grants.Grants[0].ID
}

func TestDisconnectingTheGrantPurgesThatCharactersImportsButNotManualEntriesOrAnotherWorkspace(t *testing.T) {
	w := newConWorld(t, false)
	a := w.signIn(t, pilot(conA, "Alpha"))
	b := w.signIn(t, pilot(conB, "Bravo"))
	conSceneFor(w.esi, conA)
	conSceneFor(w.esi, conB)
	w.grant(t, a, "contracts")
	w.grant(t, b, "contracts")
	w.conSync(t, a, "contracts")
	w.conSync(t, b, "contracts")
	w.eventually(t, "both workspaces' contracts to be read", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM contracts_obligations WHERE workspace_id IN ($1, $2)`, a.workspace, b.workspace) == 6
	})
	if status, raw := w.send(t, "POST", "/api/v1/obligations/manual", `{"kind":"courier","title":"By hand","volume_m3":"10"}`, a); status != 200 && status != 201 {
		t.Fatalf("manual: %d %s", status, raw)
	}
	// A job for a generation the grant is not at never reaches ESI.
	reads, done := w.esi.listRequests(), w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`)
	w.conSyncAt(t, a, "contracts", 99)
	w.eventually(t, "the stale job to be handled", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`) > done
	})
	if got := w.esi.listRequests(); got != reads {
		t.Fatalf("a stale job made %d contract list requests", got-reads)
	}
	if status, raw := w.send(t, "DELETE", "/api/v1/grants/"+w.grantID(t, a), "", a); status != 204 {
		t.Fatalf("disconnect: %d %s", status, raw)
	}

	o := w.overview(t, a)
	if len(o.Obligations) != 1 || o.Obligations[0].Origin != "manual" || len(o.Sources) != 0 {
		t.Fatalf("after the disconnect: %d obligations %+v, %d sources, want only the manual entry", len(o.Obligations), o.Obligations, len(o.Sources))
	}
	if n := w.count(t, `SELECT COUNT(*) FROM contracts_items i JOIN contracts_obligations o USING (obligation_id) WHERE o.workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d item rows of the imports remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM contracts_evidence e JOIN contracts_obligations o USING (obligation_id) WHERE o.workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d evidence rows of the imports remain", n)
	}
	w.eventually(t, "the holds of the purged imports to be released", func() bool { return w.holds(t, a.workspace) == 0 })
	if ob := w.overview(t, b); len(ob.Obligations) != 3 || len(ob.Sources) != 1 {
		t.Fatalf("B lost data when A disconnected: %d obligations, %d sources", len(ob.Obligations), len(ob.Sources))
	}
	w.eventually(t, "B to keep its hold", func() bool { return w.holds(t, b.workspace) == 1 })
}

func TestWithImportsSwitchedOffDisconnectingStillPurgesImportsAndNothingIsOffered(t *testing.T) {
	w := newConWorld(t, false, "CONTRACTS__IMPORTS_ENABLED", "false")
	a := w.signIn(t, pilot(conA, "Alpha"))
	if raw := body(t, w.do(t, "GET", "/api/v1/grants", nil, a.session)); strings.Contains(raw, "esi-contracts") {
		t.Fatalf("the contracts permission is offered with imports off: %s", raw)
	}
	if o := w.overview(t, a); o.ImportsEnabled || !o.RemindersEnabled {
		t.Fatalf("flags: %+v", o)
	}
	// A character connected for assets, with contract rows left from when imports were on.
	conSceneFor(w.esi, conA)
	w.esi.setAssets(conA, "["+asset(10, tritaniumType, 5, jitaStation, "station", "Hangar", false)+"]")
	w.grant(t, a, "assets")
	w.sql(t, `INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, character_id, contract_id, kind, role, status, title, isk_in, isk_out, collateral, items_state, version, author, created_at, updated_at, last_seen_at)
		VALUES ($1, $2, 'esi', $3, 3001, 'item_exchange', 'issuer', 'outstanding', 'Left over', 0, 0, 0, 'known', 1, 'esi', 1, 1, 1)`, strings.Repeat("a", 32), a.workspace, int64(conA))
	w.sql(t, `INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind) VALUES ($1, 0, $2, 5, 'give', 'stack')`, strings.Repeat("a", 32), tritaniumType)
	w.sql(t, `INSERT INTO contracts_sources (workspace_id, character_id, committed_at) VALUES ($1, $2, 1)`, a.workspace, int64(conA))
	// The grant carries the contracts feature from the earlier run; the purge follows the grant's
	// features, not the current switch.
	w.sql(t, `INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ($1, 'contracts', 1)`, w.grantID(t, a))
	if status, raw := w.send(t, "DELETE", "/api/v1/grants/"+w.grantID(t, a), "", a); status != 204 {
		t.Fatalf("disconnect: %d %s", status, raw)
	}
	if n := conTotal(w.conRows(t, a.workspace)); n != 0 {
		t.Fatalf("%d contracts rows of the disconnected character remain", n)
	}
}

func TestTheBuildProvidesContracts(t *testing.T) {
	e := setup(t)
	cfg := e.config(t, "WEB__ENABLED", "true", "CONTRACTS__ENABLED", "true")
	if missing := app.Unsupported(cfg); len(missing) != 0 {
		t.Fatalf("unsupported: %v", missing)
	}
}
