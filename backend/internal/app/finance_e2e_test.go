package app_test

// End-to-end tests of finance (G05 wave A): a signed-in browser consents to the wallet feature, the
// grant writes its schedule, the real scheduler and workers run grants.sync, the wallet is read from
// a controlled ESI and stored in PostgreSQL, and the console shows it. Disconnecting purges what the
// wallet imported and keeps what the pilot typed; deleting the account removes every finance row of
// the workspace and none of another. The clock is manual, so nothing waits for time to pass; the
// tests poll only for work the background loops do.
//
// Finance owns no Discord command, no Today source, no monitoring provider and writes no outbox
// message in the Rust reference (contracts/capabilities.md), so the contract check below proves that
// whatever the flow writes to the outbox still matches its frozen contract, and that nothing failed.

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const walletScope = "esi-wallet.read_character_wallet.v1"

// walletESI serves one wallet: a purchase and a sale of ten units, with their journal entries and one
// entry finance does not read. It refuses a request that carries no bearer token.
type walletESI struct {
	clk *clock.Manual
	srv *httptest.Server

	mu                  sync.Mutex
	journalReqs, txReqs int
	unauthenticated     int
	fail                bool // answer 500, as ESI does on a bad day
}

func newWalletESI(t *testing.T, clk *clock.Manual) *walletESI {
	t.Helper()
	f := &walletESI{clk: clk}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *walletESI) counts() (journal, tx, unauthenticated int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.journalReqs, f.txReqs, f.unauthenticated
}

func (f *walletESI) setFailing(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = v
}

func (f *walletESI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer ") || len(auth) < 12 {
		f.unauthenticated++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	now := time.UnixMilli(int64(f.clk.Now())).UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(5*time.Minute).Format(http.TimeFormat))
	h.Set("X-Pages", "1")
	at := func(back time.Duration) string { return now.Add(-back).Format("2006-01-02T15:04:05Z") }
	switch {
	case strings.HasSuffix(r.URL.Path, "/wallet/journal"):
		f.journalReqs++
		if f.fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `[
{"id":7000,"ref_type":"market_transaction","amount":-400.00,"context_id":5000,"context_id_type":"market_transaction_id","date":%q},
{"id":7001,"ref_type":"market_transaction","amount":1000.00,"context_id":5001,"context_id_type":"market_transaction_id","date":%q},
{"id":7002,"ref_type":"transaction_tax","amount":-8.00,"context_id":5001,"context_id_type":"market_transaction_id","date":%q},
{"id":7003,"ref_type":"bounty_prizes","amount":50000.00,"date":%q}]`, at(3*time.Hour), at(2*time.Hour), at(2*time.Hour), at(time.Hour))
	case strings.HasSuffix(r.URL.Path, "/wallet/transactions"):
		f.txReqs++
		if f.fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `[
{"transaction_id":5000,"journal_ref_id":7000,"type_id":34,"quantity":10,"unit_price":40.00,"is_buy":true,"location_id":60003760,"date":%q},
{"transaction_id":5001,"journal_ref_id":7001,"type_id":34,"quantity":10,"unit_price":100.00,"is_buy":false,"location_id":60003760,"date":%q}]`,
			at(3*time.Hour), at(2*time.Hour))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type finWorld struct {
	world
	e    env
	clk  *clock.Manual
	esi  *walletESI
	conn *pgx.Conn
}

// newFinanceWorld starts the real application with web, grants and finance on; kv overrides settings.
// The manual clock starts at the real time, because Discord interactions carry the real time.
func newFinanceWorld(t *testing.T, kv ...string) finWorld {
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
	clk := clock.NewManual(clock.Millis(time.Now().UnixMilli()))
	sso := ssotest.New(t, clk)
	dc := newFakeDiscord(t)
	esi := newWalletESI(t, clk)
	args := append([]string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "FINANCE__ENABLED", "true",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(pub), "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret,
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50"}, kv...)
	cfg := e.config(t, args...)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, e.logger(), app.Options{Clock: clk, SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL, ESIBaseURL: esi.srv.URL})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	return finWorld{world: world{r: r, sso: sso, dc: dc, priv: priv, log: e.log}, e: e, clk: clk, esi: esi, conn: pgtest.Connect(t, e.db)}
}

func (f finWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := f.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (f finWorld) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// waitFor polls for work the background loops do; on a timeout it shows the end of the log.
func (f finWorld) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			logs := f.e.log.String()
			if len(logs) > 3000 {
				logs = logs[len(logs)-3000:]
			}
			t.Fatalf("timed out waiting for %s\nschedules (next run relative to the clock): %s\nexecutions: %s\nlog tail:\n%s", what, f.schedules(), f.executions(), logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f finWorld) schedules() string {
	rows, err := f.conn.Query(context.Background(), `SELECT schedule_key, next_run_at, enabled FROM scheduled_jobs ORDER BY schedule_key`)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		var n, en int64
		if rows.Scan(&k, &n, &en) == nil {
			out = append(out, fmt.Sprintf("%s next=%d enabled=%d", k, n-int64(f.clk.Now()), en))
		}
	}
	return strings.Join(out, "; ")
}

func (f finWorld) executions() string {
	rows, err := f.conn.Query(context.Background(), `SELECT job_type, status, COUNT(*) FROM job_executions GROUP BY job_type, status ORDER BY job_type, status`)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, status string
		var n int
		if rows.Scan(&typ, &status, &n) == nil {
			out = append(out, fmt.Sprintf("%s/%s=%d", typ, status, n))
		}
	}
	return strings.Join(out, " ")
}

// session is a signed-in browser: its cookie, its anti-forgery token and its workspace.
type session struct {
	cookie    *http.Cookie
	csrf      string
	workspace string
}

func (f finWorld) signIn(t *testing.T, n uint64, name string) session {
	t.Helper()
	c := f.browserSignIn(t, pilot(n, name))
	status, m := f.me(t, c)
	if status != 200 {
		t.Fatalf("me: %d", status)
	}
	return session{cookie: c, csrf: m.CSRF, workspace: m.Workspace.ID}
}

// call sends one console request as the browser would; a state-changing method carries the origin
// and the anti-forgery token, and a payload, if any, as JSON.
func (f finWorld) call(t *testing.T, s session, method, path string, payload any) (int, string) {
	t.Helper()
	var raw []byte
	if payload != nil {
		var err error
		if raw, err = json.Marshal(payload); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, f.url(path), bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(s.cookie)
	if method != http.MethodGet {
		req.Header.Set("Origin", origin)
		req.Header.Set("X-CSRF-Token", s.csrf)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body(t, resp)
}

// connectWallet plays the consent of the finance feature for a linked character and returns the id
// of the grant it created.
func (f finWorld) connectWallet(t *testing.T, s session, n uint64, name string) string {
	t.Helper()
	status, raw := f.call(t, s, "POST", "/api/v1/grants", map[string]any{"character_id": fmt.Sprint(n), "features": []string{"finance"}})
	var started struct {
		URL string `json:"authorize_url"`
	}
	if status != 200 || json.Unmarshal([]byte(raw), &started) != nil || started.URL == "" {
		t.Fatalf("consent start: %d %s", status, raw)
	}
	if !strings.Contains(started.URL, walletScope) {
		t.Fatalf("the consent did not ask for the wallet scope: %s", started.URL)
	}
	back := f.atSSO(t, started.URL, pilot(n, name))
	done := f.do(t, "GET", back, nil, s.cookie)
	done.Body.Close()
	if done.StatusCode >= 400 {
		t.Fatalf("consent callback: %d", done.StatusCode)
	}
	var gid string
	if err := f.conn.QueryRow(context.Background(), `SELECT grant_id FROM grants_grants WHERE character_id = $1`, int64(n)).Scan(&gid); err != nil {
		t.Fatalf("the consent stored no grant: %v", err)
	}
	return gid
}

type overview struct {
	Sales []struct {
		Origin, Status, Gross string
		Profit                *string
		Reason                *string
	}
	Lots []struct {
		Origin, Quantity, Remaining string
		UnitCost                    *string `json:"unit_cost"`
	}
	Transfers []struct{ ID string }
	Sources   []struct {
		CharacterID  string `json:"character_id"`
		SkippedOther uint32 `json:"skipped_other"`
	}
	RealizedTotal  string `json:"realized_total"`
	ImportsEnabled bool   `json:"imports_enabled"`
}

func (f finWorld) overview(t *testing.T, s session) overview {
	t.Helper()
	status, raw := f.call(t, s, "GET", "/api/v1/finance", nil)
	var o overview
	if status != 200 || json.Unmarshal([]byte(raw), &o) != nil {
		t.Fatalf("overview: %d %s", status, raw)
	}
	return o
}

func (f finWorld) financeRows(t *testing.T, ws string) (lots, sales, journal, sources, transfers int) {
	t.Helper()
	c := func(table string) int {
		return f.count(t, `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, ws)
	}
	return c("finance_lots"), c("finance_sales"), c("finance_journal"), c("finance_sources"), c("finance_transfers")
}

func TestAConsentSchedulesTheWalletSyncAndTheSchedulerImportsTheWalletIntoTheConsole(t *testing.T) {
	f := newFinanceWorld(t)
	s := f.signIn(t, 90000001, "Alpha")
	// The wallet is offered with its one scope.
	status, raw := f.call(t, s, "GET", "/api/v1/grants", nil)
	if status != 200 || !strings.Contains(raw, `"id":"finance"`) || !strings.Contains(raw, walletScope) {
		t.Fatalf("grants offers: %d %s", status, raw)
	}
	gid := f.connectWallet(t, s, 90000001, "Alpha")

	// The grant and its schedule are written together: one periodic grants.sync for the wallet source.
	key := "grants-sync:" + gid + ":wallet"
	if n := f.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = $1 AND job_type = 'grants.sync' AND interval_ms = $2 AND enabled = 1`,
		key, (30 * time.Minute).Milliseconds()); n != 1 {
		t.Fatalf("schedule rows for %s = %d, want 1", key, n)
	}

	f.waitFor(t, "the wallet to be imported", func() bool {
		l, sa, j, so, _ := f.financeRows(t, s.workspace)
		return l == 1 && sa == 1 && j > 0 && so == 1
	})
	if j, tx, bad := f.esi.counts(); j != 1 || tx != 1 || bad != 0 {
		t.Fatalf("wallet reads: %d journal, %d transactions, %d without a token", j, tx, bad)
	}
	o := f.overview(t, s)
	if len(o.Lots) != 1 || len(o.Sales) != 1 || len(o.Sources) != 1 || o.Lots[0].Origin != "wallet" || o.Sales[0].Origin != "wallet" ||
		o.Sources[0].CharacterID != "90000001" || o.Sources[0].SkippedOther != 1 || !o.ImportsEnabled {
		t.Fatalf("overview after the import: %+v", o)
	}
	if o.Lots[0].Quantity != "10" || o.Lots[0].Remaining != "0" || o.Lots[0].UnitCost == nil || *o.Lots[0].UnitCost != "4000" || o.Sales[0].Gross != "100000" || o.RealizedTotal != "59200" {
		t.Fatalf("imported figures: %+v", o)
	}

	// The next period reads the wallet again and stores nothing twice.
	f.clk.Advance(34 * time.Minute) // a period of 30 minutes plus at most a tenth of it as spread
	f.waitFor(t, "the second wallet read", func() bool { j, tx, _ := f.esi.counts(); return j >= 2 && tx >= 2 })
	f.waitFor(t, "the second read to commit", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM finance_sources WHERE workspace_id = $1 AND committed_at >= $2`, s.workspace, int64(f.clk.Now())-int64(time.Minute/time.Millisecond)) == 1
	})
	if l, sa, j, so, _ := f.financeRows(t, s.workspace); l != 1 || sa != 1 || j != 3 || so != 1 {
		t.Fatalf("rows after a repeated read: %d lots %d sales %d journal %d sources, want 1 1 3 1", l, sa, j, so)
	}
}

func TestDisconnectingTheWalletPurgesWhatItImportedAndKeepsWhatThePilotTyped(t *testing.T) {
	f := newFinanceWorld(t)
	s := f.signIn(t, 90000001, "Alpha")
	gid := f.connectWallet(t, s, 90000001, "Alpha")
	f.waitFor(t, "the wallet to be imported", func() bool { l, sa, _, _, _ := f.financeRows(t, s.workspace); return l == 1 && sa == 1 })

	// A purchase typed by hand: another quantity, so the wallet never adopts it.
	status, raw := f.call(t, s, "POST", "/api/v1/finance/lots", map[string]any{"type_id": 34, "quantity": 5, "unit_cost": "12.00"})
	if status != 200 {
		t.Fatalf("manual lot: %d %s", status, raw)
	}
	if status, _ := f.call(t, s, "DELETE", "/api/v1/grants/"+gid, nil); status != 204 {
		t.Fatalf("disconnect: %d", status)
	}

	if l, sa, j, so, _ := f.financeRows(t, s.workspace); l != 1 || sa != 0 || j != 0 || so != 0 {
		t.Fatalf("after the disconnect: %d lots %d sales %d journal %d sources, want only the typed lot", l, sa, j, so)
	}
	o := f.overview(t, s)
	if len(o.Lots) != 1 || o.Lots[0].Origin != "manual" || len(o.Sales) != 0 || len(o.Sources) != 0 {
		t.Fatalf("overview after the disconnect: %+v", o)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'`); n != 0 {
		t.Fatalf("%d sync schedules outlived the grant", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM grants_pending_purges`); n != 0 {
		t.Fatalf("%d purges still owed", n)
	}
}

func TestAFailingWalletReadKeepsWhatWasImportedAndIsRetried(t *testing.T) {
	f := newFinanceWorld(t)
	s := f.signIn(t, 90000001, "Alpha")
	f.connectWallet(t, s, 90000001, "Alpha")
	f.waitFor(t, "the wallet to be imported", func() bool { l, sa, _, _, _ := f.financeRows(t, s.workspace); return l == 1 && sa == 1 })

	f.esi.setFailing(true)
	f.clk.Advance(34 * time.Minute) // a period of 30 minutes plus at most a tenth of it as spread
	f.waitFor(t, "the failing read", func() bool { j, _, _ := f.esi.counts(); return j >= 2 })
	// A failed read stages nothing and takes nothing away.
	if l, sa, j, so, _ := f.financeRows(t, s.workspace); l != 1 || sa != 1 || j != 3 || so != 1 {
		t.Fatalf("rows after a failing read: %d %d %d %d", l, sa, j, so)
	}
	before, _, _ := f.esi.counts()
	f.waitFor(t, "the failed job to be scheduled for a retry", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'retry'`) == 1
	})
	// ESI recovers; the retry is due after its back-off, which the manual clock moves past.
	f.esi.setFailing(false)
	f.clk.Advance(10 * time.Minute)
	f.waitFor(t, "the retry after the recovery", func() bool { j, tx, _ := f.esi.counts(); return j > before && tx >= 1 })
	f.waitFor(t, "the retry to succeed", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`) == 2
	})
	if l, sa, j, so, _ := f.financeRows(t, s.workspace); l != 1 || sa != 1 || j != 3 || so != 1 {
		t.Fatalf("rows after the recovery: %d %d %d %d", l, sa, j, so)
	}
}

func TestDeletingTheAccountRemovesEveryFinanceRowOfTheWorkspaceAndNoneOfAnother(t *testing.T) {
	f := newFinanceWorld(t)
	a := f.signIn(t, 90000001, "Alpha")
	b := f.signIn(t, 90000002, "Bravo")
	for _, x := range []struct {
		s    session
		n    uint64
		name string
	}{{a, 90000001, "Alpha"}, {b, 90000002, "Bravo"}} {
		f.connectWallet(t, x.s, x.n, x.name)
		if status, raw := f.call(t, x.s, "POST", "/api/v1/finance/lots", map[string]any{"type_id": 35, "quantity": 7, "unit_cost": "3.50"}); status != 200 {
			t.Fatalf("manual lot: %d %s", status, raw)
		}
		if status, raw := f.call(t, x.s, "POST", "/api/v1/finance/transfers", map[string]any{
			"kind": "isk", "from_character": fmt.Sprint(x.n), "to_character": fmt.Sprint(x.n + 100), "amount": "5.00"}); status != 200 {
			t.Fatalf("transfer: %d %s", status, raw)
		}
	}
	f.waitFor(t, "both wallets to be imported", func() bool {
		la, sa, _, _, _ := f.financeRows(t, a.workspace)
		lb, sb, _, _, _ := f.financeRows(t, b.workspace)
		return la == 2 && sa == 1 && lb == 2 && sb == 1
	})
	bl, bs, bj, bso, bt := f.financeRows(t, b.workspace)
	if bt != 1 || bj == 0 {
		t.Fatalf("workspace B before the deletion: %d %d %d %d %d", bl, bs, bj, bso, bt)
	}

	// Alpha deletes the account from Discord: the erasure reaches finance through the accounts port.
	f.discordLink(t, "1001", pilot(90000001, "Alpha"))
	yes, _ := f.ask(t, "1001", "eve-delete-account")
	if text := f.press(t, "1001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if l, sa, j, so, tr := f.financeRows(t, a.workspace); l+sa+j+so+tr != 0 {
		t.Fatalf("finance rows of the deleted workspace: %d lots %d sales %d journal %d sources %d transfers", l, sa, j, so, tr)
	}
	if l, sa, j, so, tr := f.financeRows(t, b.workspace); l != bl || sa != bs || j != bj || so != bso || tr != bt {
		t.Fatalf("workspace B after A's deletion: %d %d %d %d %d, want %d %d %d %d %d", l, sa, j, so, tr, bl, bs, bj, bso, bt)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'`); n != 1 {
		t.Fatalf("%d sync schedules left after one of two workspaces was deleted, want 1", n)
	}
}

func TestFinanceSwitchedOffServesNoRoutesButStillClearsItsData(t *testing.T) {
	f := newFinanceWorld(t, "FINANCE__ENABLED", "false")
	s := f.signIn(t, 90000001, "Alpha")
	if status, _ := f.call(t, s, "GET", "/api/v1/finance", nil); status != 404 {
		t.Fatalf("finance console while off: %d, want 404", status)
	}
	if status, _ := f.call(t, s, "POST", "/api/v1/finance/lots", map[string]any{"type_id": 34, "quantity": 1, "unit_cost": "1.00"}); status != 404 {
		t.Fatalf("finance write while off: %d, want 404", status)
	}
	if _, raw := f.call(t, s, "GET", "/api/v1/grants", nil); strings.Contains(raw, "finance") {
		t.Fatalf("the wallet is offered while finance is off: %s", raw)
	}
	// Rows left from an earlier run with the module on must still go with their workspace.
	f.exec(t, `INSERT INTO finance_lots (lot_id, workspace_id, origin, type_id, quantity, unit_cost, acquired_at, version, author, created_at, updated_at)
VALUES ($1, $2, 'manual', 34, 1, 100, 1, 1, 'test', 1, 1)`, strings.Repeat("a", 32), s.workspace)
	f.discordLink(t, "1001", pilot(90000001, "Alpha"))
	yes, _ := f.ask(t, "1001", "eve-delete-account")
	if text := f.press(t, "1001", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM finance_lots`); n != 0 {
		t.Fatalf("%d finance rows survived the deletion of a workspace while finance was off", n)
	}
}

func TestWithWalletImportsOffTheWalletIsNotOfferedButTypedRecordsWork(t *testing.T) {
	f := newFinanceWorld(t, "FINANCE__IMPORTS_ENABLED", "false")
	s := f.signIn(t, 90000001, "Alpha")
	if _, raw := f.call(t, s, "GET", "/api/v1/grants", nil); strings.Contains(raw, "finance") {
		t.Fatalf("the wallet is offered while imports are off: %s", raw)
	}
	if status, raw := f.call(t, s, "POST", "/api/v1/grants", map[string]any{"character_id": "90000001", "features": []string{"finance"}}); status < 400 {
		t.Fatalf("a wallet consent was accepted while imports are off: %d %s", status, raw)
	}
	if status, raw := f.call(t, s, "POST", "/api/v1/finance/lots", map[string]any{"type_id": 34, "quantity": 5, "unit_cost": "12.00"}); status != 200 {
		t.Fatalf("typed lot: %d %s", status, raw)
	}
	o := f.overview(t, s)
	if o.ImportsEnabled || len(o.Lots) != 1 || o.Lots[0].Origin != "manual" {
		t.Fatalf("overview with imports off: %+v", o)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'`); n != 0 {
		t.Fatalf("%d sync schedules with imports off", n)
	}
}

func TestAnotherWorkspaceCannotReadOrChangeThisOnesFinanceRecords(t *testing.T) {
	f := newFinanceWorld(t)
	a := f.signIn(t, 90000001, "Alpha")
	b := f.signIn(t, 90000002, "Bravo")
	status, raw := f.call(t, a, "POST", "/api/v1/finance/lots", map[string]any{"type_id": 34, "quantity": 5, "unit_cost": "12.00"})
	var made struct{ ID string }
	if status != 200 || json.Unmarshal([]byte(raw), &made) != nil || made.ID == "" {
		t.Fatalf("typed lot: %d %s", status, raw)
	}
	if o := f.overview(t, b); len(o.Lots) != 0 {
		t.Fatalf("B sees A's lot: %+v", o)
	}
	if status, _ := f.call(t, b, "DELETE", "/api/v1/finance/lots/"+made.ID, nil); status != 404 {
		t.Fatalf("B deleting A's lot: %d, want 404", status)
	}
	if status, _ := f.call(t, b, "PUT", "/api/v1/finance/lots/"+made.ID+"/category", map[string]any{"category": "gas", "version": 1}); status != 404 {
		t.Fatalf("B classifying A's lot: %d, want 404", status)
	}
	if status, _ := f.call(t, a, "DELETE", "/api/v1/finance/lots/"+made.ID, nil); status != 204 {
		t.Fatalf("A deleting its own lot: %d", status)
	}
}

// Every envelope the finance flow writes is checked against the frozen contract of its job type, and
// the flow must not have failed a single job. Finance itself publishes none: this keeps the check in
// place for the day it does (docs/development/build-baseline.md).
func TestEveryEnvelopeTheFinanceFlowWritesMatchesItsContract(t *testing.T) {
	f := newFinanceWorld(t)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	s := f.signIn(t, 90000001, "Alpha")
	f.connectWallet(t, s, 90000001, "Alpha")
	f.waitFor(t, "the wallet to be imported", func() bool { l, sa, _, _, _ := f.financeRows(t, s.workspace); return l == 1 && sa == 1 })
	f.waitFor(t, "the flow to settle", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			f.count(t, `SELECT COUNT(*) FROM outbox WHERE status = 'pending'`) == 0
	})
	rows, err := f.conn.Query(context.Background(), `SELECT event_type, envelope FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, env string
		if err := rows.Scan(&typ, &env); err != nil {
			t.Fatal(err)
		}
		if err := reg.Validate([]byte(env)); err != nil {
			t.Errorf("%s envelope breaks its contract: %v\n%s", typ, err, env)
		}
	}
	if got := f.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status = 'succeeded'`); got == 0 {
		t.Error("no grants.sync execution succeeded, so the flow was not the real one")
	}
	if got := f.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
}
