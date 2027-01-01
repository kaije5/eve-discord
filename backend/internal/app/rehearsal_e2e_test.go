package app_test

// G06.6: the rehearsal of the G07 switch, in process. A synthetic database in the shape the Rust
// backend left at L02 (scripts/rehearsal/seed-rust-era.sql) goes through the real cutover tool
// (the library the command wraps) and is then started by the real Go application with a fake
// EVE SSO, fake ESI and fake Discord. Nothing here reads a deployment or reaches the network.
// scripts/rehearse-cutover.sh runs the same flow with the built binaries, the real backup and
// restore scripts, and timings; these tests keep the claims it records true in CI.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

const (
	rehearsalSeed = "../../../scripts/rehearsal/seed-rust-era.sql"
	// rehearsalNow is just after the synthetic rows were written (seed-rust-era.sql).
	rehearsalNow = clock.Millis(1_790_000_010_000)
	wsOne        = "00000000000000000000000000000001"
)

type rehearsal struct {
	e      env
	clk    *clock.Manual
	legacy string
	ms     []migrate.Migration
}

// newRehearsal migrates an empty database to L02 (0001 to 0050) and loads the synthetic Rust-era
// population. The Go migrator writes the same history table the Rust build reads, so the result
// has the shape of the deployed schema.
func newRehearsal(t *testing.T) *rehearsal {
	t.Helper()
	e := setup(t)
	if _, err := app.Migrate(context.Background(), e.config(t), e.logger()); err != nil {
		t.Fatal(err)
	}
	ms, err := migrate.LoadVerified("../../../migrations/postgres")
	if err != nil {
		t.Fatal(err)
	}
	r := &rehearsal{e: e, clk: clock.NewManual(rehearsalNow), legacy: e.ns.Prefix + "-rust", ms: ms}
	seed, err := os.ReadFile(rehearsalSeed)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, string(seed))
	return r
}

// connect opens a short-lived connection: the cutover tool refuses a database that has another
// session, so no session of the test may stay open while it runs.
func (r *rehearsal) connect(t *testing.T) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), r.e.db.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (r *rehearsal) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	c := r.connect(t)
	defer c.Close(context.Background())
	if _, err := c.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%v\n%.200s", err, q)
	}
}

func (r *rehearsal) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	c := r.connect(t)
	defer c.Close(context.Background())
	var n int
	if err := c.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	return n
}

func (r *rehearsal) text(t *testing.T, q string, args ...any) string {
	t.Helper()
	c := r.connect(t)
	defer c.Close(context.Background())
	var s *string
	if err := c.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%v\n%s", err, q)
	}
	if s == nil {
		return "<null>"
	}
	return *s
}

// digest is a hash of the full content of the named tables.
func (r *rehearsal) digest(t *testing.T, tables ...string) string {
	t.Helper()
	h := sha256.New()
	for _, tb := range tables {
		body := r.text(t, fmt.Sprintf(`SELECT COALESCE(string_agg(to_jsonb(x)::text, E'\n' ORDER BY to_jsonb(x)::text), '') FROM %s x`, tb))
		h.Write([]byte(tb + "\n" + body + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

var rehearsalTables = []string{
	"accounts_workspaces", "accounts_users", "accounts_characters", "grants_grants", "grants_features", "grants_sync_state",
	"grants_pending_purges", "accounts_pending_removals", "market_alerts_alerts", "market_alerts_events", "market_alerts_notifications",
	"inventory_reservations", "logistics_pending_releases", "logistics_trips", "logistics_holds", "contracts_obligations",
	"contracts_reminders", "outbox", "job_executions", "job_completion_guards", "scheduled_jobs",
}

// businessRecords and obligations are what a cutover must carry forward byte for byte.
var carriedTables = []string{"grants_pending_purges", "accounts_pending_removals", "inventory_reservations", "logistics_pending_releases",
	"logistics_trips", "logistics_holds", "contracts_obligations", "contracts_reminders", "accounts_users", "accounts_characters", "market_alerts_alerts"}

func (r *rehearsal) options(apply, accept bool, ns string) cutover.Options {
	return cutover.Options{DatabaseURL: secret.New(r.e.db.URL), ExpectDatabase: r.e.db.Name, Migrations: r.ms, Redis: r.e.ns.Client,
		LegacyNamespace: r.legacy, NewNamespace: ns, Apply: apply, AcceptUncertain: accept, Clock: r.clk}
}

func (r *rehearsal) hasLedger(t *testing.T) bool {
	t.Helper()
	return r.count(t, `SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = 'cutover'`) == 1
}

func TestRehearsalRefusesAnAlteredMigrationChecksum(t *testing.T) {
	r := newRehearsal(t)
	r.exec(t, `UPDATE _sqlx_migrations SET checksum = decode(repeat('00', 48), 'hex') WHERE version = 50`)
	before := r.digest(t, rehearsalTables...)

	rep, err := cutover.Run(context.Background(), r.options(false, true, r.e.ns.Prefix))
	if err == nil && (rep == nil || len(rep.Blockers) == 0) {
		t.Fatalf("a dry run on an altered history reported no blocker: %+v", rep)
	}
	if _, err := cutover.Run(context.Background(), r.options(true, true, r.e.ns.Prefix)); !errors.Is(err, cutover.ErrRefused) {
		t.Fatalf("apply on an altered history: %v, want a refusal", err)
	}
	if r.hasLedger(t) || r.digest(t, rehearsalTables...) != before {
		t.Fatal("a refused run left a trace")
	}
	// The Go server, which would migrate on start, refuses the same history.
	if _, err := app.Start(context.Background(), r.e.config(t), r.e.logger()); err == nil || !strings.Contains(err.Error(), "migrations") {
		t.Fatalf("start on an altered history: %v", err)
	}
}

func TestRehearsalAbortBeforeTheApplyChangesNothing(t *testing.T) {
	r := newRehearsal(t)
	before := r.digest(t, rehearsalTables...)

	rep, err := cutover.Run(context.Background(), r.options(false, false, r.e.ns.Prefix))
	if err != nil || rep == nil || len(rep.Blockers) == 0 {
		t.Fatalf("dry run without acceptance: rep=%+v err=%v, want a blocker for the uncertain send", rep, err)
	}
	if !strings.Contains(strings.ToLower(rep.Text()), "uncertain") {
		t.Fatalf("the report does not name the uncertain send:\n%s", rep.Text())
	}
	if _, err := cutover.Run(context.Background(), r.options(true, false, r.e.ns.Prefix)); !errors.Is(err, cutover.ErrRefused) {
		t.Fatalf("apply without acceptance: %v", err)
	}
	if r.hasLedger(t) || r.digest(t, rehearsalTables...) != before {
		t.Fatal("an aborted run changed the copy")
	}
	if _, err := app.Start(context.Background(), r.e.config(t, "DATABASE__REQUIRE_CUTOVER", "true"), r.e.logger()); err == nil || !strings.Contains(err.Error(), "cutover") {
		t.Fatalf("Go started on a copy that was never cut over: %v", err)
	}
}

// rehearsalESI answers markets from the fake order book and everything else from the assets fake.
func rehearsalESI(t *testing.T, clk *clock.Manual) (string, *fakeESI) {
	t.Helper()
	market, assets := newFakeESI(t, clk), newAssetsESI(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, rq *http.Request) {
		if strings.HasPrefix(rq.URL.Path, "/markets/") {
			market.handle(w, rq)
			return
		}
		assets.handle(w, rq)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, market
}

type switched struct {
	invWorld
	r   *rehearsal
	cfg *config.Config
	clk *clock.Manual
	stp context.CancelFunc
}

// startGo starts the Go application on the cut-over copy, as G07 step 5 does, with the start gate on.
func (r *rehearsal) startGo(t *testing.T, esiURL string, kv ...string) *switched {
	t.Helper()
	s, err := r.tryStartGo(t, esiURL, kv...)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return s
}

// tryStartGo starts Go like startGo and returns the start error instead of failing the test.
func (r *rehearsal) tryStartGo(t *testing.T, esiURL string, kv ...string) (*switched, error) {
	t.Helper()
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sso := ssotest.New(t, r.clk)
	dc := newFakeDiscord(t)
	base := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"DATABASE__REQUIRE_CUTOVER", "true", "WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50",
		"EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret}
	cfg := r.e.config(t, append(base, kv...)...)
	ctx, cancel := context.WithCancel(context.Background())
	run, err := app.StartWith(ctx, cfg, r.e.logger(), app.Options{Clock: r.clk, SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL, ESIBaseURL: esiURL})
	if err != nil {
		cancel()
		return nil, err
	}
	s := &switched{r: r, cfg: cfg, clk: r.clk, stp: cancel, invWorld: invWorld{world: world{r: run, sso: sso, dc: dc, log: r.e.log}}}
	t.Cleanup(s.stop)
	return s, nil
}

func (s *switched) stop() {
	if s.stp != nil {
		s.stp()
		_ = s.world.r.Wait()
		s.stp = nil
	}
}

func (s *switched) dms() int { return len(s.dc.sent("POST", "/messages")) }

func (s *switched) samples(t *testing.T) int {
	return s.r.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'FetchMarketOrders' AND status = 'succeeded' AND idempotency_key NOT LIKE 'k-%'`)
}

// The successful run: the apply, the start of Go and the checks of G07 steps 3 to 6 that need no
// real Discord or EVE, plus the scenarios the plan names for G06.6.
func TestRehearsalSwitchRetiresRustEffectsAndGoStartsCleanly(t *testing.T) {
	r := newRehearsal(t)
	esiURL, esi := rehearsalESI(t, r.clk)
	esi.setBook(400, 300) // the best sell is below the seeded alert's threshold of 5.00
	ctx := context.Background()

	// Dry run first: a report and nothing written.
	before := r.digest(t, rehearsalTables...)
	rep, err := cutover.Run(ctx, r.options(false, true, r.e.ns.Prefix))
	if err != nil || rep == nil || len(rep.Blockers) != 0 {
		t.Fatalf("dry run: err=%v rep=%+v", err, rep)
	}
	if r.hasLedger(t) || r.digest(t, rehearsalTables...) != before {
		t.Fatal("the dry run wrote something")
	}
	t.Logf("dry run report:\n%s", rep.Text())

	carried, guards := r.digest(t, carriedTables...), r.digest(t, "job_completion_guards")
	if _, err := cutover.Run(ctx, r.options(true, true, r.e.ns.Prefix)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if r.digest(t, carriedTables...) != carried {
		t.Fatal("the apply changed a business record or a durable obligation")
	}
	if r.digest(t, "job_completion_guards") != guards {
		t.Fatal("the apply changed a completion guard")
	}

	// A process on another namespace is refused: the marker names the fresh one.
	if _, err := app.StartWith(ctx, r.e.config(t, "DATABASE__REQUIRE_CUTOVER", "true", "REDIS__KEY_NAMESPACE", r.e.ns.Prefix+"-other"), r.e.logger(), app.Options{Clock: r.clk}); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("start on another namespace: %v", err)
	}

	// Uncertain send and a job committed before acknowledgment, right after the apply.
	const ev2 = `SELECT state || '/' || COALESCE(last_error, '') FROM market_alerts_notifications n JOIN market_alerts_events e USING (event_id) WHERE e.event_key = 'ev2'`
	if got := r.text(t, ev2); got != "failed/unconfirmed by cutover" {
		t.Fatalf("the uncertain send is %q, want failed/unconfirmed by cutover", got)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'k-pending-but-done'`); n != 0 {
		t.Fatalf("the late-acknowledged job is still in the outbox (%d rows)", n)
	}
	legacyExecs := r.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'`)

	s := r.startGo(t, esiURL)
	if code, _ := get(t, s.world.r, "/readyz"); code != 200 {
		t.Fatalf("readyz %d", code)
	}
	ev, err := app.WorkReport(ctx, s.cfg, r.e.logger())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev)
	t.Logf("work report: %s", raw)
	if n := r.count(t, `SELECT COUNT(*) FROM outbox WHERE idempotency_key LIKE 'k-%' AND status = 'pending'`); n != 0 {
		t.Fatalf("%d legacy outbox rows can still publish", n)
	}
	if status, _ := s.me(t, &http.Cookie{Name: "eve_session", Value: "a-session-from-the-rust-era"}); status != 401 {
		t.Fatalf("an old session was accepted: %d", status)
	}

	// The seeded alert crosses on the first collection: exactly one message, for a new event. The
	// seven Rust-era notifications are never sent, whatever their state.
	s.waitFor(t, "the first Go-era crossing", func() bool { return s.dms() == 1 })
	collected := s.samples(t)
	s.clk.Advance(20 * time.Minute)
	s.waitFor(t, "a market collection after the reset", func() bool { return s.samples(t) > collected })
	t.Logf("schedules after the reset: %s", r.text(t, `SELECT string_agg(schedule_key || ' enabled=' || enabled || ' next=' || (next_run_at - 1790000010000), '; ' ORDER BY schedule_key) FROM scheduled_jobs`))
	t.Logf("executions of unported schedule types: %s", r.text(t, `SELECT COALESCE(string_agg(job_type || ':' || status || ':' || COALESCE(error_category,''), ', '), 'none') FROM job_executions WHERE job_type = 'RunRetention' AND idempotency_key NOT LIKE 'k-%'`))
	if s.dms() != 1 {
		t.Fatalf("messages after the reset = %d, want exactly the one fresh crossing", s.dms())
	}
	if got := r.text(t, ev2); got != "failed/unconfirmed by cutover" {
		t.Fatalf("the uncertain send changed to %q", got)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'`); n != legacyExecs {
		t.Fatalf("Rust-era executions went from %d to %d: finished work ran again", legacyExecs, n)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'k-%' AND status = 'running'`); n != 0 {
		t.Fatalf("%d Rust-era attempts are still running", n)
	}

	// The carried-forward purge and character removal are finished by the Go start.
	s.waitFor(t, "the carried purge and removal to be finished", func() bool {
		return r.count(t, `SELECT COUNT(*) FROM grants_pending_purges`) == 0 && r.count(t, `SELECT COUNT(*) FROM accounts_pending_removals`) == 0
	})

	// Fresh consent replaces a Rust-sealed grant with one sealed by a Go-era key.
	u := s.signIn(t, ssotest.Claims{Character: 9001, Name: "Alpha", Owner: "owner-Alpha"})
	if u.workspace != wsOne {
		t.Fatalf("the returning pilot landed in workspace %s", u.workspace)
	}
	s.grantAssets(t, u)
	if got := r.text(t, `SELECT status || '/' || (generation > 3)::text || '/' || (key_id <> 'rust-key-1')::text FROM grants_grants WHERE character_id = 9001`); got != "active/true/true" {
		t.Fatalf("the grant after fresh consent: %s", got)
	}
	if n := r.count(t, `SELECT COUNT(*) FROM grants_grants WHERE key_id = 'rust-key-1' AND status <> 'needs_reauth'`); n != 0 {
		t.Fatalf("%d Rust-sealed grants are usable", n)
	}
	s.stop()

	// A fresh Redis after the reset: the namespace is wiped (a lost volume), Go starts again, and
	// recovery comes from PostgreSQL. Nothing legacy is republished and nothing is sent twice.
	r.e.ns.Wipe(ctx)
	execs := r.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'`)
	s2 := r.startGo(t, esiURL)
	if code, _ := get(t, s2.world.r, "/readyz"); code != 200 {
		t.Fatalf("readyz after a Redis loss: %d", code)
	}
	was := s2.samples(t)
	s2.clk.Advance(20 * time.Minute)
	s2.waitFor(t, "the recurring work to continue on a fresh Redis", func() bool { return s2.samples(t) > was })
	if got := r.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'k-%'`); got != execs {
		t.Fatalf("a Redis loss republished Rust-era work: %d executions, was %d", got, execs)
	}
	if s2.dms() != 0 {
		t.Fatalf("the restart after a Redis loss sent %d messages", s2.dms())
	}
	// A repeat of the tool on the finished copy changes nothing.
	again := r.digest(t, "outbox", "market_alerts_notifications", "grants_grants")
	if _, err := cutover.Run(ctx, r.options(true, true, r.e.ns.Prefix)); err != nil {
		t.Fatalf("repeat apply: %v", err)
	}
	if r.digest(t, "outbox", "market_alerts_notifications", "grants_grants") != again {
		t.Fatal("a repeat of the tool changed Go-era state")
	}
}

// A purge the Go start cannot finish stays owed, does not stop the start, and is finished by the
// next start. The Rust backend finished removals at start and swept purges hourly; the Go start
// must do the same at least once, or a cutover would strand them (a "lost purge").
func TestRehearsalAFailedCarriedPurgeStaysOwedAndIsFinishedOnTheNextStart(t *testing.T) {
	r := newRehearsal(t)
	esiURL, _ := rehearsalESI(t, r.clk)
	if _, err := cutover.Run(context.Background(), r.options(true, true, r.e.ns.Prefix)); err != nil {
		t.Fatal(err)
	}
	// The imported-stock table is unavailable: the removal and the purge both fail. The start
	// still succeeds, and both rows stay owed. The recovery runs inside the start, before the loops.
	r.exec(t, `ALTER TABLE inventory_snapshots RENAME TO inventory_snapshots_down`)
	s := r.startGo(t, esiURL)
	if p, rm := r.count(t, `SELECT COUNT(*) FROM grants_pending_purges`), r.count(t, `SELECT COUNT(*) FROM accounts_pending_removals`); p != 1 || rm != 1 {
		t.Fatalf("with the stock table down: %d owed purges and %d owed removals, want 1 and 1", p, rm)
	}
	s.stop()
	r.exec(t, `ALTER TABLE inventory_snapshots_down RENAME TO inventory_snapshots`)
	r.startGo(t, esiURL)
	if p, rm := r.count(t, `SELECT COUNT(*) FROM grants_pending_purges`), r.count(t, `SELECT COUNT(*) FROM accounts_pending_removals`); p != 0 || rm != 0 {
		t.Fatalf("after the next start: %d owed purges and %d owed removals, want none", p, rm)
	}
}

// New grants need a key: Go will not start without one, will not open what a Rust key sealed, and
// fails closed (leaving the row alone) when the key that sealed a Go-era grant is gone.
func TestRehearsalGrantKeys(t *testing.T) {
	r := newRehearsal(t)
	esiURL, _ := rehearsalESI(t, r.clk)
	if _, err := cutover.Run(context.Background(), r.options(true, true, r.e.ns.Prefix)); err != nil {
		t.Fatal(err)
	}

	// No key configured: the configuration is refused before anything starts, without a secret.
	var pairs []config.Pair
	for _, kv := range [][2]string{{"APP__ENVIRONMENT", "test"}, {"APP__BIND_ADDR", "127.0.0.1:0"}, {"APP__PUBLIC_BASE_URL", "http://localhost:8080"},
		{"DISCORD__APPLICATION_ID", "111"}, {"DISCORD__BOT_TOKEN", "bot-canary-token"}, {"EVE__CLIENT_ID", "id"}, {"EVE__CLIENT_SECRET", "eve-canary-secret"},
		{"EVE__REDIRECT_URI", "http://localhost:8080/auth/callback"}, {"DATABASE__URL", r.e.db.URL}, {"REDIS__URL", r.e.ns.URL}} {
		pairs = append(pairs, config.Pair{Key: p + kv[0], Value: kv[1]})
	}
	if _, err := config.FromPairs(pairs); err == nil || !strings.Contains(err.Error(), "ENCRYPTION_KEY") || strings.Contains(err.Error(), "canary") {
		t.Fatalf("a configuration without the encryption key: %v", err)
	}

	// Rust-sealed rows are never opened by a Go key ring.
	ring, err := vault.New(bytes.Repeat([]byte{7}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Open(grantsapp.Sealed{KeyID: "rust-key-1", Bytes: []byte{1, 2}}, grantsapp.Binding{}); !errors.Is(err, grantsapp.ErrLegacyKey) {
		t.Fatalf("open of a Rust-sealed row: %v", err)
	}

	// Fresh consent, then the key that sealed the new grant disappears: the row is left alone.
	s := r.startGo(t, esiURL)
	u := s.signIn(t, ssotest.Claims{Character: 9001, Name: "Alpha", Owner: "owner-Alpha"})
	s.grantAssets(t, u)
	const row = `SELECT status || '/' || key_id || '/' || encode(refresh_ciphertext, 'hex') FROM grants_grants WHERE character_id = 9001`
	sealed := r.text(t, row)
	if strings.Contains(sealed, "rust-key-1") || !strings.HasPrefix(sealed, "active/") {
		t.Fatalf("the new grant: %s", sealed)
	}
	s.stop()
	// A process that does not hold the key of a sealed credential refuses to start, names only the
	// key id, and leaves the row alone.
	if s2, err := r.tryStartGo(t, esiURL, "SECURITY__ENCRYPTION_KEY", "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVowMTIzNDU="); err == nil {
		s2.stop()
		t.Fatal("a process without the key of a stored credential started")
	} else if !strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "QUJDREVG") {
		t.Fatalf("start error: %v", err)
	}
	if got := r.text(t, row); got != sealed {
		t.Fatalf("a missing key changed the grant row: %s, was %s", got, sealed)
	}
}
