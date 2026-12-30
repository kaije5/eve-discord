package app_test

// End-to-end tests of the colonies module (G05 wave A) through the real composition root:
// browser sign-in, consent for the colonies feature at a controlled EVE SSO, the grant sync job,
// the layout commit, reminders and the private message, collection receipts and erasure. ESI,
// Discord and the SSO are controlled servers. The reminder tests use a manual clock; the erasure
// test uses the system clock because it signs Discord interactions with the wall time.
//
// A consent writes the periodic grants.sync schedule of the colonies source, so with a manual clock
// the real scheduler runs the syncs. Only the system-clock test writes the outbox row itself.

import (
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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/memory"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	colA      = 90000001
	colB      = 90000002
	colPlanet = 40000001
	colOre    = 2268
)

// planetsESI serves the planets of characters: a list and one layout per planet.
type planetsESI struct {
	srv *httptest.Server

	mu      sync.Mutex
	layouts map[uint64]map[uint64]string // character -> planet -> layout
	auth    []string
}

func newPlanetsESI(t *testing.T) *planetsESI {
	t.Helper()
	f := &planetsESI{layouts: map[uint64]map[uint64]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 3 || parts[0] != "characters" || parts[2] != "planets" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ch, _ := strconv.ParseUint(parts[1], 10, 64)
		w.Header().Set("Content-Type", "application/json")
		if len(parts) == 3 {
			var items []string
			for p := range f.layouts[ch] {
				items = append(items, fmt.Sprintf(`{"planet_id":%d,"planet_type":"barren","solar_system_id":30000001,"upgrade_level":4,"num_pins":3,"owner_id":%d,"last_update":"2026-12-22T10:00:00Z"}`, p, ch))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
			return
		}
		p, _ := strconv.ParseUint(parts[3], 10, 64)
		body, ok := f.layouts[ch][p]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *planetsESI) set(ch, planet uint64, layout string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.layouts[ch] == nil {
		f.layouts[ch] = map[uint64]string{}
	}
	f.layouts[ch][planet] = layout
}

// layoutWithExpiry is one planet: an extractor that runs until expiry with four heads, a storage
// with 300 units of ore, and a factory whose contents ESI did not report.
func layoutWithExpiry(install, expiry time.Time) string {
	const f = "2006-01-02T15:04:05Z"
	return fmt.Sprintf(`{"links":[],"pins":[
 {"pin_id":1,"type_id":2848,"latitude":0.1,"longitude":0.2,"install_time":%q,"expiry_time":%q,
  "extractor_details":{"cycle_time":1800,"head_count":4,"product_type_id":%d,"qty_per_cycle":100,"heads":[]}},
 {"pin_id":2,"type_id":2473,"contents":[{"type_id":%d,"amount":300}]},
 {"pin_id":3,"type_id":2470,"factory_details":{"schematic_id":65}}],
 "routes":[]}`, install.UTC().Format(f), expiry.UTC().Format(f), colOre, colOre)
}

type colWorld struct {
	world
	e    env
	clk  *clock.Manual // nil under the system clock
	esi  *planetsESI
	dm   *dmDiscord
	conn *pgx.Conn
	seq  int
}

// newColWorld starts the application with colonies, grants and the web on. A manual clock starts at
// start0 and the app talks to a Discord that records private messages; with the system clock the
// Discord side is the interaction-signing world of the account tests.
func newColWorld(t *testing.T, manual bool) *colWorld {
	t.Helper()
	return newColWorldWith(t, manual)
}

// newColWorldWith starts the world with extra configuration pairs (key, value, ...).
func newColWorldWith(t *testing.T, manual bool, extra ...string) *colWorld {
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
	w := &colWorld{e: e, esi: newPlanetsESI(t), dm: newDMDiscord(t), conn: pgtest.Connect(t, e.db)}
	var clk clock.Clock = clock.System{}
	if manual {
		w.clk = clock.NewManual(start0)
		clk = w.clk
	}
	sso := ssotest.New(t, clk)
	fd := newFakeDiscord(t)
	kv := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "COLONIES__ENABLED", "true",
		"EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret,
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50"}
	kv = append(kv, extra...)
	discordURL := fd.srv.URL
	if manual {
		discordURL = w.dm.srv.URL
	} else {
		kv = append(kv, "DISCORD__PUBLIC_KEY", hex.EncodeToString(pub))
	}
	cfg := e.config(t, kv...)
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
	return w
}

func (w *colWorld) now() clock.Millis {
	if w.clk != nil {
		return w.clk.Now()
	}
	return clock.System{}.Now()
}

func (w *colWorld) at(d time.Duration) time.Time { return time.UnixMilli(int64(w.now())).Add(d) }

func (w *colWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *colWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// eventually polls for work the background loops do.
func (w *colWorld) eventually(t *testing.T, what string, cond func() bool) {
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

// post sends a JSON body with the anti-forgery proof of a signed-in browser.
func (w *colWorld) post(t *testing.T, path, payload, csrf string, c *http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", w.url(path), strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(c)
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// connect gives a signed-in browser's character the colonies feature through the real consent
// flow and returns the grant id and generation.
func (w *colWorld) connect(t *testing.T, c *http.Cookie, m me, character uint64, claims ssotest.Claims) (string, int64) {
	t.Helper()
	resp := w.post(t, "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["colonies"]}`, character), m.CSRF, c)
	raw := body(t, resp)
	var start struct {
		URL string `json:"authorize_url"`
	}
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &start) != nil || start.URL == "" {
		t.Fatalf("consent start: %d %s", resp.StatusCode, raw)
	}
	back := w.atSSO(t, start.URL, claims)
	done := w.do(t, "GET", back, nil, c)
	text := body(t, done)
	if done.StatusCode >= 400 {
		t.Fatalf("consent callback: %d %s", done.StatusCode, text)
	}
	var grant string
	var gen int64
	if err := w.conn.QueryRow(context.Background(),
		`SELECT grant_id, generation FROM grants_grants WHERE character_id = $1`, int64(character)).Scan(&grant, &gen); err != nil {
		t.Fatalf("no grant after consent: %v", err)
	}
	return grant, gen
}

// sync writes the outbox row a grants scheduler would write for the colonies source.
func (w *colWorld) sync(t *testing.T, grant string, gen int64) {
	t.Helper()
	w.seq++
	now := w.now()
	env := job.Envelope{
		JobID:          fmt.Sprintf("00000000-0000-4000-8000-%012d", w.seq),
		JobType:        "grants.sync",
		SchemaVersion:  1,
		CreatedAt:      int64(now),
		ScheduledFor:   int64(now),
		CorrelationID:  fmt.Sprintf("11111111-0000-4000-8000-%012d", w.seq),
		IdempotencyKey: fmt.Sprintf("e2e-colonies-sync-%d", w.seq),
		Payload:        json.RawMessage(fmt.Sprintf(`{"grant_id":%q,"source":"colonies","expected_generation":%d}`, grant, gen)),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ($1, 'grants.sync', $2, $3, $4, 'pending', $5, $5)`, env.JobID, jobs.AuthRefresh.Suffix(), string(raw), env.IdempotencyKey, int64(now))
}

// syncAndWait runs one sync and waits until its job finished. With a manual clock the consent's own
// schedule does it: the clock moves past one interval and the real scheduler enqueues grants.sync.
// With the system clock a schedule would wait a quarter of an hour, so the test writes the outbox
// row the scheduler would write.
func (w *colWorld) syncAndWait(t *testing.T, grant string, gen int64) {
	t.Helper()
	before := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`)
	if w.clk != nil {
		w.clk.Advance(17 * time.Minute) // the 15 minute interval plus at most a tenth of spread
	} else {
		w.sync(t, grant, gen)
	}
	w.eventually(t, "the sync job to succeed", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`) > before
	})
}

// scheduled is the number of periodic sync schedules of the colonies source.
func (w *colWorld) scheduled(t *testing.T) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%:colonies' AND job_type = 'grants.sync' AND interval_ms = $1 AND enabled = 1`,
		int64(15*time.Minute/time.Millisecond))
}

// discordUser links a Discord user, with consent for private messages, to a workspace.
func (w *colWorld) discordUser(t *testing.T, discord int64, workspace string) {
	t.Helper()
	w.sql(t, `INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) VALUES ($1, $2, 1, $3)`,
		discord, workspace, int64(start0))
}

type overviewBody struct {
	Colonies []struct {
		PlanetID string `json:"planet_id"`
		Pins     []struct {
			PinID  string  `json:"pin_id"`
			Expiry *string `json:"expiry_unix_ms"`
		}
		Expected []struct {
			PinID  string  `json:"pin_id"`
			Kind   string  `json:"kind"`
			Amount *string `json:"amount"`
			Basis  string  `json:"basis"`
		}
		Flags []struct {
			Kind string `json:"kind"`
		}
	}
	Pickups []struct {
		PickupID string  `json:"pickup_id"`
		State    string  `json:"state"`
		Amount   *string `json:"collected"`
	}
}

func (w *colWorld) overview(t *testing.T, c *http.Cookie) overviewBody {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/colonies", nil, c)
	raw := body(t, resp)
	var o overviewBody
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &o) != nil {
		t.Fatalf("colonies overview: %d %s", resp.StatusCode, raw)
	}
	return o
}

// Found by the parity harness: with reminders off the reference creates no tick schedule, and
// Go created one whenever the module was on.
func TestWithRemindersOffNoReminderScheduleIsCreated(t *testing.T) {
	w := newColWorldWith(t, true, "COLONIES__REMINDERS_ENABLED", "false")
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'colonies-reminders'`); got != 0 {
		t.Fatalf("the reminder schedule exists %d times with reminders off, want 0", got)
	}
}

func TestAConsentedColonyIsReadAndExpiryRemindsOnceAndARestartedExtractorNeverSendsTheOldReminder(t *testing.T) {
	w := newColWorld(t, true)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'colonies-reminders' AND enabled = 1`); got != 1 {
		t.Fatalf("the reminder schedule exists %d times after start, want 1", got)
	}

	expiry := w.at(30 * time.Hour)
	w.esi.set(colA, colPlanet, layoutWithExpiry(w.at(-18*time.Hour), expiry))
	session := w.browserSignIn(t, pilot(colA, "Alpha"))
	_, m := w.me(t, session)
	w.discordUser(t, 111, m.Workspace.ID)
	grant, gen := w.connect(t, session, m, colA, pilot(colA, "Alpha"))
	if n := w.scheduled(t); n != 1 {
		t.Fatalf("the consent wrote %d colonies sync schedules, want 1", n)
	}
	if o := w.overview(t, session); len(o.Colonies) != 0 {
		t.Fatalf("a colony exists before any sync: %+v", o)
	}

	w.syncAndWait(t, grant, gen)
	o := w.overview(t, session)
	if len(o.Colonies) != 1 || o.Colonies[0].PlanetID != strconv.Itoa(colPlanet) {
		t.Fatalf("overview after the sync: %+v", o)
	}
	col := o.Colonies[0]
	var extractorExpiry bool
	for _, p := range col.Pins {
		if p.PinID == "1" && p.Expiry != nil {
			extractorExpiry = true
		}
	}
	if !extractorExpiry {
		t.Fatalf("the extractor has no expiry: %+v", col.Pins)
	}
	// Forecast is not stock: every expected line is labeled an assumption.
	if len(col.Expected) == 0 {
		t.Fatalf("no forecast for a running extractor: %+v", col)
	}
	for _, e := range col.Expected {
		if e.Basis != "assumed" {
			t.Errorf("forecast line %+v is not labeled assumed", e)
		}
		if e.PinID == "3" {
			t.Errorf("a factory whose contents ESI did not report got a forecast line: %+v", e)
		}
	}
	// Partial data: the factory's contents were absent, so none are stored (not an empty stack).
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_pin_contents WHERE pin_id = 3`); n != 0 {
		t.Fatalf("%d content rows invented for an unobserved factory", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_pin_contents WHERE pin_id = 2`); n != 1 {
		t.Fatalf("storage content rows = %d, want 1", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending'`); n != 2 {
		t.Fatalf("pending reminders after the first sync = %d, want 2 (24h and 2h)", n)
	}
	if got := w.dm.total(); got != 0 {
		t.Fatalf("%d messages before any lead window began", got)
	}

	// 23 hours are left: the 24h lead is due, once, however often the tick runs.
	w.clk.Advance(7 * time.Hour)
	w.eventually(t, "the 24h reminder", func() bool { return len(w.dm.to("111")) == 1 })
	w.clk.Advance(10 * time.Minute)
	w.eventually(t, "a second tick to run", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'ColoniesReminderTick' AND status = 'succeeded'`) >= 2
	})
	if got := len(w.dm.to("111")); got != 1 {
		t.Fatalf("messages after another tick = %d, want 1", got)
	}

	// The extractor is restarted: ESI shows a new install and expiry. The reminders of the old
	// expiry close unsent, and a new pair exists.
	w.esi.set(colA, colPlanet, layoutWithExpiry(w.at(0), w.at(48*time.Hour)))
	w.syncAndWait(t, grant, gen)
	// An earlier periodic sync can still be finishing, and it read the old layout. When it
	// finishes after the clock moved, it records a cool-down of half the interval from that later
	// instant and the run that follows the change is skipped, as in the reference. The clock is
	// then moved once more, past the cool-down, so the next scheduled run reads the new layout.
	extra, last := 0, time.Now()
	w.eventually(t, "the reminders of the new expiry", func() bool {
		if w.count(t, `SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending' AND expiry_at <> $1`, expiry.UnixMilli()) == 2 {
			return true
		}
		if w.clk != nil && extra < 3 && time.Since(last) > 3*time.Second && w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'running'`) == 0 {
			// Idle and still on the old layout: wait one poll per step, then step again.
			extra, last = extra+1, time.Now()
			w.clk.Advance(17 * time.Minute)
		}
		return false
	})
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending' AND expiry_at = $1`, expiry.UnixMilli()); n != 0 {
		t.Fatalf("%d reminders of the old expiry are still pending", n)
	}

	// Past the old expiry the old reminders would have been due; only the new 24h lead is.
	w.clk.Advance(25 * time.Hour)
	w.eventually(t, "the reminder of the new expiry", func() bool { return len(w.dm.to("111")) == 2 })
	w.clk.Advance(10 * time.Minute)
	w.eventually(t, "a further tick to run", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'ColoniesReminderTick' AND status = 'succeeded'`) >= 4
	})
	if got := len(w.dm.to("111")); got != 2 {
		t.Fatalf("messages in total = %d, want 2", got)
	}
	// The message reaches Discord before the row is marked sent, so the record is awaited.
	w.eventually(t, "both reminders to be recorded as sent", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM colonies_reminders WHERE state = 'sent'`) == 2
	})
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_reminders WHERE state = 'sent' AND expiry_at = $1`, expiry.UnixMilli()); n != 1 {
		t.Fatalf("the old expiry has %d sent reminders, want only the one sent before the restart", n)
	}
	// The fake ESI appends under its lock while the app may still be polling.
	w.esi.mu.Lock()
	auths := append([]string(nil), w.esi.auth...)
	w.esi.mu.Unlock()
	for _, a := range auths {
		if a == "" || strings.Contains(a, "refresh") {
			t.Errorf("an ESI request carried the authorization %q", a)
		}
	}

	// Every envelope the flow wrote matches its contract.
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
	for _, typ := range []string{"grants.sync", "ColoniesReminderTick"} {
		if seen[typ] == 0 {
			t.Errorf("the flow wrote no %s envelope, so its contract was not checked", typ)
		}
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
}

func TestACollectionReceiptIsConfirmedOnceAndMovesNoStock(t *testing.T) {
	w := newColWorld(t, true)
	w.esi.set(colA, colPlanet, layoutWithExpiry(w.at(-18*time.Hour), w.at(30*time.Hour)))
	session := w.browserSignIn(t, pilot(colA, "Alpha"))
	_, m := w.me(t, session)
	grant, gen := w.connect(t, session, m, colA, pilot(colA, "Alpha"))
	w.syncAndWait(t, grant, gen)

	ws, err := id.ParseWorkspace(m.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := authority.Mint(ws)
	svc := w.r.Colonies()
	ctx := context.Background()
	ch := id.NewCharacter(colA)

	// The colony forecasts ore and stores 300 of it; the real inventory service, which holds this
	// workspace, knows none of it, so no hold on that ore can be made.
	store := memory.New()
	store.AddWorkspace(ws)
	stock := app.NewStock(store, clock.NewManual(start0), id.NewSequence("e2e"), true)
	ore := inventory.GroupKey{Source: inventory.CharacterSource(ch), LocationID: 60003760, TypeID: colOre}
	noStock := func(when string) {
		t.Helper()
		var ins *inventory.InsufficientError
		_, err := stock.Inventory.Reserve(ctx, a, inventory.ReserveRequest{IdempotencyKey: "hold-" + when, OwnerRef: "e2e", Group: ore, Quantity: 1})
		if !errors.As(err, &ins) || ins.Available != 0 {
			t.Fatalf("%s: a hold on colony ore was possible or failed for another reason: %v", when, err)
		}
	}
	if ov, err := svc.Overview(ctx, a); err != nil || len(ov.Colonies) != 1 || len(ov.Colonies[0].Expected) == 0 {
		t.Fatalf("no forecast to compare with stock: %+v %v", ov, err)
	}
	noStock("forecast")

	p, err := svc.ProposePickup(ctx, a, ch, colPlanet, id.Type(colOre), 200)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if mv, err := svc.Collected(ctx, ws); err != nil || len(mv) != 0 {
		t.Fatalf("a proposal moved stock: %v %v", mv, err)
	}
	noStock("proposal")
	if _, err := svc.ProposePickup(ctx, a, ch, colPlanet, id.Type(colOre), 1_000_000); err == nil {
		t.Fatal("a pickup far over what storage and forecast allow was proposed")
	}
	got, err := svc.ConfirmPickup(ctx, a, p.ID, 180, "receipt-1")
	if err != nil || got.Collected == nil || *got.Collected != 180 {
		t.Fatalf("confirm: %+v %v", got, err)
	}
	// A retry with the same key is the same receipt; another amount under it is a conflict.
	again, err := svc.ConfirmPickup(ctx, a, p.ID, 180, "receipt-1")
	if err != nil || again.ID != got.ID {
		t.Fatalf("the retry: %+v %v", again, err)
	}
	if _, err := svc.ConfirmPickup(ctx, a, p.ID, 170, "receipt-1"); err == nil {
		t.Fatal("a different amount under the same key was accepted")
	}
	mv, err := svc.Collected(ctx, ws)
	if err != nil || len(mv) != 1 {
		t.Fatalf("collected movements after one receipt: %v %v", mv, err)
	}
	// A confirmed receipt is a movement for inventory to take in when told; it is not stock itself.
	noStock("receipt")
	o := w.overview(t, session)
	if len(o.Pickups) != 1 || o.Pickups[0].State != "confirmed" || o.Pickups[0].Amount == nil || *o.Pickups[0].Amount != "180" {
		t.Fatalf("the overview shows %+v", o.Pickups)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_pickups WHERE state = 'confirmed'`); n != 1 {
		t.Fatalf("confirmed pickups = %d", n)
	}
}

func TestAnotherWorkspaceCannotReadOrConfirmAndErasingAnAccountRemovesOnlyItsColonies(t *testing.T) {
	w := newColWorld(t, false)
	for _, ch := range []uint64{colA, colB} {
		w.esi.set(ch, colPlanet, layoutWithExpiry(w.at(-18*time.Hour), w.at(30*time.Hour)))
	}
	// Alpha is linked to Discord user 1001 first, then signs in with the browser: one workspace.
	if page := w.discordLink(t, "1001", pilot(colA, "Alpha")); !strings.Contains(page, "Alpha") {
		t.Fatalf("link page: %q", page)
	}
	alpha := w.browserSignIn(t, pilot(colA, "Alpha"))
	bravo := w.browserSignIn(t, pilot(colB, "Bravo"))
	_, ma := w.me(t, alpha)
	_, mb := w.me(t, bravo)
	if ma.Workspace.ID == mb.Workspace.ID {
		t.Fatal("two pilots share a workspace")
	}
	ga, na := w.connect(t, alpha, ma, colA, pilot(colA, "Alpha"))
	gb, nb := w.connect(t, bravo, mb, colB, pilot(colB, "Bravo"))
	w.syncAndWait(t, ga, na)
	w.syncAndWait(t, gb, nb)

	// Each browser sees its own colony only.
	for _, c := range []struct {
		cookie *http.Cookie
		who    string
	}{{alpha, "Alpha"}, {bravo, "Bravo"}} {
		if o := w.overview(t, c.cookie); len(o.Colonies) != 1 {
			t.Fatalf("%s sees %d colonies", c.who, len(o.Colonies))
		}
	}
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_layouts WHERE workspace_id = $1`, ma.Workspace.ID); n != 1 {
		t.Fatalf("alpha layouts = %d", n)
	}

	// Alpha's pickup, then a foreign confirmation attempt.
	wsA, _ := id.ParseWorkspace(ma.Workspace.ID)
	wsB, _ := id.ParseWorkspace(mb.Workspace.ID)
	svc := w.r.Colonies()
	ctx := context.Background()
	pk, err := svc.ProposePickup(ctx, authority.Mint(wsA), id.NewCharacter(colA), colPlanet, id.Type(colOre), 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfirmPickup(ctx, authority.Mint(wsB), pk.ID, 100, "foreign"); err == nil {
		t.Fatal("another workspace confirmed a pickup it does not own")
	}
	if _, err := svc.ConfirmPickup(ctx, authority.Mint(wsA), pk.ID, 100, "own"); err != nil {
		t.Fatal(err)
	}

	// Alpha deletes the account in Discord.
	yes, _ := w.ask(t, "1001", "eve-delete-account")
	if text := w.press(t, "1001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	for _, table := range []string{"colonies_layouts", "colonies_reminders", "colonies_pickups", "colonies_observations"} {
		if n := w.count(t, `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, ma.Workspace.ID); n != 0 {
			t.Errorf("%s still holds %d rows of the deleted workspace", table, n)
		}
	}
	if n := w.count(t, `SELECT COUNT(*) FROM colonies_layouts WHERE workspace_id = $1`, mb.Workspace.ID); n != 1 {
		t.Fatalf("bravo layouts after alpha's deletion = %d, want 1", n)
	}
	if o := w.overview(t, bravo); len(o.Colonies) != 1 {
		t.Fatalf("bravo overview after alpha's deletion: %+v", o)
	}
}
