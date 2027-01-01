package app_test

// End-to-end tests of the first useful flow (G04.2): market data to market alerts to a private
// Discord message, through the real scheduler, PostgreSQL, Redis, job workers and the Discord
// adapter. ESI and Discord are controlled servers; the clock is manual, so nothing waits for time
// to pass. The tests poll only for work that runs in the background loops.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	alertsdomain "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	forgeRegion = 10000002
	tritanium   = 34
	jita        = 60003760
	refresh     = 5 * time.Minute
)

var start0 = clock.Millis(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC).UnixMilli())

// fakeESI serves one market's orders and history and counts the requests that reach it.
type fakeESI struct {
	clk *clock.Manual
	srv *httptest.Server

	mu                     sync.Mutex
	sell, buy              int64 // best prices, hundredths
	version                int
	orderReqs, historyReqs int
	// pages is the page count of the order book (1 when zero); page2Sell is the price of the one
	// sell order page 2 holds, and page2Version is bumped when that page alone changes.
	pages, page2Version int
	page2Sell           int64
}

func newFakeESI(t *testing.T, clk *clock.Manual) *fakeESI {
	t.Helper()
	f := &fakeESI{clk: clk, sell: 12_000, buy: 9_000, version: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func isk(h int64) string { return fmt.Sprintf("%d.%02d", h/100, h%100) }

func (f *fakeESI) setBook(sell, buy int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sell, f.buy = sell, buy
	f.version++
}

// setPage2 changes page 2 alone: its ETag moves, page 1's stays.
func (f *fakeESI) setPage2(sell int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.page2Sell = sell
	f.page2Version++
}

func (f *fakeESI) requests() (orders, history int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orderReqs, f.historyReqs
}

func (f *fakeESI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.UnixMilli(int64(f.clk.Now())).UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(refresh).Format(http.TimeFormat))
	h.Set("X-Pages", fmt.Sprint(max(f.pages, 1)))
	switch {
	case strings.HasPrefix(r.URL.Path, fmt.Sprintf("/markets/%d/orders", forgeRegion)):
		f.orderReqs++
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			fmt.Sscan(p, &page)
		}
		etag := fmt.Sprintf(`"v%d"`, f.version)
		if page == 2 {
			etag = fmt.Sprintf(`"v%d-page2-%d"`, f.version, f.page2Version)
		}
		h.Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if page == 2 {
			fmt.Fprintf(w, `[{"duration":90,"is_buy_order":false,"issued":"2026-12-29T10:00:00Z","location_id":%d,"min_volume":1,"order_id":9,"price":%s,"range":"region","system_id":30000142,"type_id":%d,"volume_remain":1000,"volume_total":1000}]`,
				jita, isk(f.page2Sell), tritanium)
			return
		}
		order := func(n int, buy bool, price int64) string {
			return fmt.Sprintf(`{"duration":90,"is_buy_order":%t,"issued":"2026-12-29T10:00:00Z","location_id":%d,"min_volume":1,"order_id":%d,"price":%s,"range":"region","system_id":30000142,"type_id":%d,"volume_remain":1000,"volume_total":1000}`,
				buy, jita, n, isk(price), tritanium)
		}
		fmt.Fprintf(w, "[%s,%s,%s,%s]", order(1, false, f.sell), order(2, false, f.sell+500), order(3, true, f.buy), order(4, true, f.buy-100))
	case strings.HasPrefix(r.URL.Path, fmt.Sprintf("/markets/%d/history", forgeRegion)):
		f.historyReqs++
		h.Set("ETag", `"history"`)
		var days []string
		for k := 1; k <= 10; k++ {
			d := now.AddDate(0, 0, -k).Format("2006-01-02")
			days = append(days, fmt.Sprintf(`{"average":100.00,"date":%q,"highest":110.00,"lowest":90.00,"order_count":50,"volume":1000}`, d))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(days, ","))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// dmDiscord records every private message and which user it was for; a user can be made to refuse.
type dmDiscord struct {
	srv *httptest.Server

	mu         sync.Mutex
	dms        []dm
	refuse     map[string]int // recipient -> Discord error code answered with 403
	registered string         // the last command registration body
}

type dm struct{ To, Body string }

func newDMDiscord(t *testing.T) *dmDiscord {
	t.Helper()
	d := &dmDiscord{refuse: map[string]int{}}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/users/@me/channels":
			var b struct {
				Recipient string `json:"recipient_id"`
			}
			_ = json.Unmarshal(raw, &b)
			fmt.Fprintf(w, `{"id":"5%s"}`, b.Recipient)
		case r.Method == http.MethodPut: // the registration of the slash commands
			d.mu.Lock()
			d.registered = string(raw)
			d.mu.Unlock()
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			to := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/channels/5"), "/")
			to = strings.TrimSuffix(to, "/messages")
			d.mu.Lock()
			code := d.refuse[to]
			if code == 0 {
				d.dms = append(d.dms, dm{To: to, Body: string(raw)})
			}
			d.mu.Unlock()
			if code != 0 {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, `{"message":"refused","code":%d}`, code)
				return
			}
			_, _ = w.Write([]byte(`{"id":"901"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *dmDiscord) to(user string) []dm {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []dm
	for _, m := range d.dms {
		if m.To == user {
			out = append(out, m)
		}
	}
	return out
}

func (d *dmDiscord) total() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.dms)
}

type marketWorld struct {
	e    env
	clk  *clock.Manual
	esi  *fakeESI
	dc   *dmDiscord
	conn *pgx.Conn
	cfg  *config.Config
	r    *app.Running
	stop context.CancelFunc
}

func newMarketWorld(t *testing.T, kv ...string) *marketWorld {
	t.Helper()
	e := setup(t)
	clk := clock.NewManual(start0)
	w := &marketWorld{e: e, clk: clk, esi: newFakeESI(t, clk), dc: newDMDiscord(t), conn: pgtest.Connect(t, e.db)}
	w.cfg = e.config(t, append([]string{"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50"}, kv...)...)
	w.startApp(t) // applies the schema
	t.Cleanup(func() { w.stopApp(t) })
	w.sql(t, `INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, 'The Forge', 'the forge')`, forgeRegion)
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES ($1, 'Tritanium', 'tritanium', 1)`, tritanium)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', $2)`, jita, forgeRegion)
	return w
}

func (w *marketWorld) startApp(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, w.cfg, w.e.logger(), app.Options{Clock: w.clk, DiscordBaseURL: w.dc.srv.URL, ESIBaseURL: w.esi.srv.URL})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	w.r, w.stop = r, cancel
}

func (w *marketWorld) stopApp(t *testing.T) {
	t.Helper()
	if w.stop == nil {
		return
	}
	w.stop()
	_ = w.r.Wait()
	w.stop = nil
}

func (w *marketWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *marketWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *marketWorld) text(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s *string
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if s == nil {
		return "<null>"
	}
	return *s
}

// user adds a Discord user with a workspace, with or without notification consent.
func (w *marketWorld) user(t *testing.T, discord int64, consent bool) id.DiscordUser {
	t.Helper()
	ws := fmt.Sprintf("%032x", discord)
	w.sql(t, `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1)`, ws)
	var consentAt *int64
	if consent {
		v := int64(start0)
		consentAt = &v
	}
	w.sql(t, `INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) VALUES ($1, $2, 1, $3)`, discord, ws, consentAt)
	return id.NewDiscordUser(uint64(discord))
}

func (w *marketWorld) alert(t *testing.T, owner id.DiscordUser, hundredths int64, d alertsdomain.Direction) alertsapp.AlertID {
	t.Helper()
	p, err := money.NewPrice(hundredths)
	if err != nil {
		t.Fatal(err)
	}
	th, err := alertsdomain.AbsoluteThreshold(p, d)
	if err != nil {
		t.Fatal(err)
	}
	aid, err := w.r.Alerts().Create(context.Background(), owner, alertsapp.Spec{
		Market: market.Market{Region: forgeRegion, Type: tritanium}, Scope: market.Region(), Side: market.Sell, Threshold: th, Repeat: true})
	if err != nil {
		t.Fatalf("create alert: %v", err)
	}
	return aid
}

// waitFor polls for work the background loops do. On a timeout it shows the schedules and the end
// of the log, which is what the failure needs.
func (w *marketWorld) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			rows, _ := w.conn.Query(context.Background(), `SELECT schedule_key, next_run_at, enabled FROM scheduled_jobs ORDER BY schedule_key`)
			var sched []string
			for rows != nil && rows.Next() {
				var k string
				var n int64
				var en int64
				_ = rows.Scan(&k, &n, &en)
				sched = append(sched, fmt.Sprintf("%s next=%d enabled=%d", k, n-int64(w.clk.Now()), en))
			}
			if rows != nil {
				rows.Close()
			}
			logs := w.e.log.String()
			if len(logs) > 3000 {
				logs = logs[len(logs)-3000:]
			}
			t.Fatalf("timed out waiting for %s\nschedules (next run relative to the clock): %v\nlog tail:\n%s", what, sched, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTwoUsersWatchingOneMarketCostOneCollectionAndGetTheirOwnPrivateDecisions(t *testing.T) {
	w := newMarketWorld(t)
	alice, bob := w.user(t, 111, true), w.user(t, 222, true)
	carol, dave := w.user(t, 333, false), w.user(t, 444, true)
	w.alert(t, alice, 10_000, alertsdomain.Above) // best ask is 120.00: met
	w.alert(t, bob, 11_000, alertsdomain.Above)   // met
	w.alert(t, carol, 10_000, alertsdomain.Above) // met, but carol never agreed to messages
	w.alert(t, dave, 5_000, alertsdomain.Below)   // not met

	w.waitFor(t, "both consenting users to be messaged", func() bool { return len(w.dc.to("111")) == 1 && len(w.dc.to("222")) == 1 })
	w.waitFor(t, "three crossings to be recorded", func() bool { return w.count(t, `SELECT COUNT(*) FROM market_alerts_events`) == 3 })
	w.waitFor(t, "the history collection", func() bool { _, h := w.esi.requests(); return h == 1 })

	if orders, history := w.esi.requests(); orders != 1 || history != 1 {
		t.Fatalf("four alerts on one market caused %d order and %d history collections, want 1 and 1", orders, history)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_data_subscriptions`); got != 1 {
		t.Fatalf("subscriptions = %d, want 1", got)
	}
	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 4 {
		t.Fatalf("demand = %d, want one hold per alert", got)
	}

	a, b := w.dc.to("111")[0].Body, w.dc.to("222")[0].Body
	if !strings.Contains(a, "100.00 ISK") || strings.Contains(a, "110.00 ISK") {
		t.Fatalf("alice's message must carry her own threshold only: %s", a)
	}
	if !strings.Contains(b, "110.00 ISK") || strings.Contains(b, "100.00 ISK") {
		t.Fatalf("bob's message must carry his own threshold only: %s", b)
	}
	if !strings.Contains(a, "120.00 ISK") || !strings.Contains(b, "120.00 ISK") {
		t.Fatalf("both messages report the shared price: %s | %s", a, b)
	}
	if len(w.dc.to("333")) != 0 || len(w.dc.to("444")) != 0 {
		t.Fatal("a user without consent, or without a crossing, was messaged")
	}
	if got := w.text(t, `SELECT delivery FROM market_alerts_events WHERE owner_id = 333`); got != "suppressed_no_consent" {
		t.Fatalf("carol's crossing delivery = %s", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_alerts_events WHERE owner_id = 444`); got != 0 {
		t.Fatalf("dave has %d crossings, want 0", got)
	}
	w.waitFor(t, "both notifications to be recorded as sent", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent' AND attempts = 1`) == 2
	})

	// A refresh is one more collection, whoever watches. A fall below every threshold re-arms the
	// alerts and sends nothing.
	w.esi.setBook(9_500, 9_000)
	w.clk.Advance(refresh + time.Minute) // past the scheduler's jitter
	w.waitFor(t, "the second collection", func() bool { o, _ := w.esi.requests(); return o == 2 })
	w.waitFor(t, "every alert to be evaluated on the new snapshot", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_alerts WHERE phase = 'armed'`) == 4
	})
	if orders, _ := w.esi.requests(); orders != 2 {
		t.Fatalf("a refresh caused %d collections in total, want 2", orders)
	}
	if got := w.dc.total(); got != 2 {
		t.Fatalf("messages after the refresh = %d, want the same 2", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_alerts_events`); got != 3 {
		t.Fatalf("events after the refresh = %d, want the same 3", got)
	}
}

func TestACrashAfterTheSendNeverSendsAgainAndASettledJobStaysSettledAfterRetention(t *testing.T) {
	w := newMarketWorld(t)
	alice := w.user(t, 111, true)
	w.alert(t, alice, 10_000, alertsdomain.Above)
	w.waitFor(t, "the message", func() bool { return len(w.dc.to("111")) == 1 })
	w.waitFor(t, "the notification to be recorded", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`) == 1
	})
	eventID := w.count(t, `SELECT event_id FROM market_alerts_events`)

	// The process dies after the claim and the request, before the result is saved. That is the
	// state a crash leaves: the row is "sending" and the message exists at Discord.
	w.stopApp(t)
	w.sql(t, `UPDATE market_alerts_notifications SET state = 'sending', last_error = NULL, updated_at = $1 WHERE event_id = $2`, int64(start0), eventID)
	// A second job for the same attempt, as a redelivery after the crash would be.
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
SELECT 'redelivery-' || event_id, event_type, queue,
       jsonb_set(jsonb_set(envelope::jsonb, '{job_id}', to_jsonb(gen_random_uuid()::text)), '{idempotency_key}', to_jsonb(idempotency_key || ':redelivery'))::text,
       idempotency_key || ':redelivery', 'pending', 0, created_at
FROM outbox WHERE event_type = 'SendNotification' AND idempotency_key = $1`, fmt.Sprintf("market-dm:%d:1", eventID))
	w.clk.Advance(2 * time.Minute) // far beyond the worker timeout
	w.startApp(t)

	w.waitFor(t, "the redelivered job to settle the row", func() bool {
		return w.text(t, `SELECT state || '/' || COALESCE(last_error, '') FROM market_alerts_notifications WHERE event_id = $1`, eventID) == "failed/unconfirmed"
	})
	if got := len(w.dc.to("111")); got != 1 {
		t.Fatalf("messages after the crash and restart = %d: an unconfirmed send was repeated", got)
	}
	if orders, _ := w.esi.requests(); orders != 1 {
		t.Fatalf("a restart caused %d order collections in total, want the original 1", orders)
	}

	// Retention deletes the finished executions; the guard must keep the job from running again.
	w.sql(t, `DELETE FROM job_executions WHERE job_type = 'SendNotification'`)
	if w.count(t, `SELECT COUNT(*) FROM job_completion_guards WHERE idempotency_key = $1`, fmt.Sprintf("market-dm:%d:1", eventID)) != 1 {
		t.Fatal("retention left no completion guard for the first attempt")
	}
	w.sql(t, `DELETE FROM outbox WHERE idempotency_key = $1`, fmt.Sprintf("market-dm:%d:1", eventID))
	w.sql(t, `UPDATE market_alerts_notifications SET state = 'pending', attempts = 0, last_error = NULL WHERE event_id = $1`, eventID)
	w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ('replay-1', 'SendNotification', 'jobs:notifications', $1, $2, 'pending', 0, 0)`,
		fmt.Sprintf(`{"job_id":"00000000-0000-4000-8000-0000000000aa","job_type":"SendNotification","schema_version":1,"created_at":%d,"scheduled_for":%d,"attempt":0,"correlation_id":"00000000-0000-4000-9000-0000000000aa","idempotency_key":"market-dm:%d:1","payload":{"event_id":%d,"attempt":1}}`,
			int64(start0), int64(start0), eventID, eventID), fmt.Sprintf("market-dm:%d:1", eventID))
	w.waitFor(t, "the replayed job to be skipped as a duplicate", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_id = '00000000-0000-4000-8000-0000000000aa' AND status = 'skipped_duplicate'`) == 1
	})
	if got := len(w.dc.to("111")); got != 1 {
		t.Fatalf("a replay after retention sent %d messages in total, want 1", got)
	}
}

func TestARefusedMessageBlocksTheUserAndIsNeverRetried(t *testing.T) {
	w := newMarketWorld(t)
	erin := w.user(t, 555, true)
	w.dc.mu.Lock()
	w.dc.refuse["555"] = 50007 // the user disabled messages from this app
	w.dc.mu.Unlock()
	w.alert(t, erin, 10_000, alertsdomain.Above)
	w.waitFor(t, "the delivery to be settled", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed'`) == 1
	})
	w.waitFor(t, "the block to be recorded with accounts", func() bool {
		return w.text(t, `SELECT delivery_code FROM accounts_users WHERE discord_user_id = 555`) == "blocked"
	})
	if got := w.count(t, `SELECT attempts FROM market_alerts_notifications`); got != 1 {
		t.Fatalf("a permanent refusal was sent %d times, want 1", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM outbox WHERE event_type = 'SendNotification'`); got != 1 {
		t.Fatalf("send jobs = %d: a permanent refusal queued a retry", got)
	}
}

func TestErasingAUserRemovesTheirAlertsAndReleasesTheMarketOnlyWhenNobodyElseHoldsIt(t *testing.T) {
	w := newMarketWorld(t)
	alice, bob := w.user(t, 111, true), w.user(t, 222, true)
	w.alert(t, alice, 10_000, alertsdomain.Above)
	w.alert(t, alice, 5_000, alertsdomain.Below) // not met
	w.alert(t, bob, 10_000, alertsdomain.Above)
	w.waitFor(t, "both messages", func() bool { return len(w.dc.to("111")) == 1 && len(w.dc.to("222")) == 1 })
	w.waitFor(t, "both notifications to settle", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`) == 2
	})

	removed, err := w.r.EraseUser(context.Background(), alice)
	if err != nil || removed == 0 {
		t.Fatalf("erase = %d, %v", removed, err)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = 111`); got != 0 {
		t.Fatalf("alerts left for the erased user = %d", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_alerts_events WHERE owner_id = 111`); got != 0 {
		t.Fatalf("crossings left for the erased user = %d", got)
	}
	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 1 {
		t.Fatalf("demand = %d, want only bob's hold", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 2 {
		t.Fatalf("schedules = %d: the market must stay collected for bob", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = 222 AND status = 'active'`); got != 1 {
		t.Fatalf("bob's alert was touched")
	}

	if _, err := w.r.EraseUser(context.Background(), bob); err != nil {
		t.Fatal(err)
	}
	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 0 {
		t.Fatalf("demand after the last erase = %d", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 0 {
		t.Fatalf("schedules after the last erase = %d, want none: nobody needs the market", got)
	}
}

func TestARestartKeepsDemandSchedulesAndAlertsAndRepairsAMissingHold(t *testing.T) {
	w := newMarketWorld(t)
	alice := w.user(t, 111, true)
	aid := w.alert(t, alice, 10_000, alertsdomain.Above)
	w.waitFor(t, "the message", func() bool { return len(w.dc.to("111")) == 1 })
	w.stopApp(t)

	// A hold lost between an alert's commit and its registration, as a crash there would leave it.
	w.sql(t, `DELETE FROM market_data_demand_holders`)
	w.sql(t, `UPDATE market_data_subscriptions SET demand = 0`)
	w.sql(t, `DELETE FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`)
	// A schedule is anchored at the instant it is created, and a run slot executes once: a repaired
	// schedule created at the very instant of the lost one would repeat that slot's idempotency key.
	w.clk.Advance(time.Minute)
	w.startApp(t)

	if got := w.count(t, `SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions`); got != 1 {
		t.Fatalf("demand after restart = %d, want the alert's hold back", got)
	}
	if got := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`); got != 2 {
		t.Fatalf("schedules after restart = %d, want orders and history", got)
	}
	// The repaired schedule collects again once its interval has passed; the unchanged book is a
	// 304, and the crossing is not repeated.
	w.clk.Advance(refresh + time.Minute)
	w.waitFor(t, "a collection after the restart", func() bool { o, _ := w.esi.requests(); return o >= 2 })
	w.waitFor(t, "the alert to stay a single crossing", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_events WHERE alert_id = $1`, int64(aid)) == 1
	})
	if got := len(w.dc.to("111")); got != 1 {
		t.Fatalf("messages after restart = %d, want 1", got)
	}
}

// Every envelope a real flow writes is checked against the frozen contract of its job type. Tests
// that decode a payload with the type that wrote it cannot see a wire-form mistake; the schema can.
func TestEveryEnvelopeTheRealFlowWritesMatchesItsContract(t *testing.T) {
	w := newMarketWorld(t)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	alice := w.user(t, 111, true)
	w.alert(t, alice, 10_000, alertsdomain.Above)
	w.waitFor(t, "the message and the history collection", func() bool {
		_, h := w.esi.requests()
		return len(w.dc.to("111")) == 1 && h == 1
	})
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
		seen[typ]++
		if err := reg.Validate([]byte(env)); err != nil {
			t.Errorf("%s envelope breaks its contract: %v\n%s", typ, err, env)
		}
	}
	for _, typ := range []string{"EvaluateMarketAlerts", "MarketSnapshotUpdated", "MarketBaselineUpdated", "SendNotification"} {
		if seen[typ] == 0 {
			t.Errorf("the flow wrote no %s envelope, so its contract was not checked", typ)
		}
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
}

// A quiet market answers 304 to every refresh. Each 304 is ESI confirming the book, so the price
// stays fresh past the freshness limit although its data time is old; the data time itself does
// not move, and the first changed book replaces the price and ends the confirmation.
func TestAQuietMarketStaysFreshOn304sAndARealChangeStillShowsAtOnce(t *testing.T) {
	w := newMarketWorld(t)
	alice := w.user(t, 111, true)
	aid := w.alert(t, alice, 5_000_000, alertsdomain.Above) // never crosses
	w.waitFor(t, "the first collection", func() bool { o, _ := w.esi.requests(); return o >= 1 })
	w.waitFor(t, "the stored snapshot", func() bool { return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots`) == 1 })
	observed := int64(w.clk.Now())
	summary := func() alertsapp.Summary {
		t.Helper()
		s, err := w.r.Alerts().Summary(context.Background(), alice, aid)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	want := 1
	// Four refreshes, 24 minutes in all: past the 15-minute limit, every one a 304.
	for i := 0; i < 4; i++ {
		w.clk.Advance(refresh + time.Minute)
		want++
		w.waitFor(t, "a 304 refresh", func() bool { o, _ := w.esi.requests(); return o >= want })
		w.waitFor(t, "the confirmation", func() bool {
			return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE confirmed_at >= $1`, int64(w.clk.Now())) == 1
		})
	}
	if got := w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE observed_at = $1`, observed); got != 1 {
		t.Fatalf("a 304 moved the observation time (rows still at %d: %d)", observed, got)
	}
	s := summary()
	if s.Price.Freshness.Kind != market.Fresh || s.Price.ObservedAt == nil || int64(*s.Price.ObservedAt) != observed || s.Price.Price == nil || s.Price.Price.Hundredths() != 12_000 {
		t.Fatalf("after 304s the price is %+v, want fresh, the old data time and the same price", s.Price)
	}

	// The book changes: the next refresh is a 200, with its own observation and no confirmation.
	w.esi.setBook(13_000, 9_000)
	w.clk.Advance(refresh + time.Minute)
	w.waitFor(t, "the changed book", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE observed_at = $1 AND confirmed_at IS NULL`, int64(w.clk.Now())) == 1
	})
	s = summary()
	if s.Price.Freshness.Kind != market.Fresh || s.Price.Price == nil || s.Price.Price.Hundredths() != 13_000 || int64(*s.Price.ObservedAt) != int64(w.clk.Now()) {
		t.Fatalf("after the change the price is %+v", s.Price)
	}

}

// A market of two pages: a 304 on page 1 must never hide a change on page 2. Every refresh asks
// for both pages conditionally; while both answer 304 the price stays fresh, and the moment page 2
// alone changes the whole market is read again, stored as a new observation with no confirmation,
// and the price is the new one. (ADR 0048 amendment.)
func TestAChangeOnPageTwoIsNeverHiddenByAPageOne304(t *testing.T) {
	w := newMarketWorld(t)
	w.esi.mu.Lock()
	w.esi.pages, w.esi.page2Sell = 2, 13_000 // page 2 holds a sell order that is not the best
	w.esi.mu.Unlock()
	alice := w.user(t, 111, true)
	aid := w.alert(t, alice, 5_000_000, alertsdomain.Above) // never crosses
	w.waitFor(t, "the first collection", func() bool { o, _ := w.esi.requests(); return o >= 2 })
	w.waitFor(t, "the stored snapshot", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE cardinality(page_etags) = 2`) == 1
	})
	observed := int64(w.clk.Now())
	summary := func() alertsapp.Summary {
		t.Helper()
		s, err := w.r.Alerts().Summary(context.Background(), alice, aid)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	want := 2
	for i := 0; i < 4; i++ { // 24 minutes of 304s on both pages: past the freshness limit
		w.clk.Advance(refresh + time.Minute)
		want += 2
		w.waitFor(t, "a refresh of both pages", func() bool { o, _ := w.esi.requests(); return o >= want })
		w.waitFor(t, "the confirmation", func() bool {
			return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE confirmed_at >= $1`, int64(w.clk.Now())) == 1
		})
	}
	if s := summary(); s.Price.Freshness.Kind != market.Fresh || int64(*s.Price.ObservedAt) != observed || s.Price.Price.Hundredths() != 12_000 {
		t.Fatalf("after all-304 refreshes the price is %+v", s.Price)
	}

	// Page 2 alone changes, and now holds the best sell price.
	w.esi.setPage2(11_800)
	w.clk.Advance(refresh + time.Minute)
	w.waitFor(t, "the changed market", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE observed_at = $1 AND confirmed_at IS NULL`, int64(w.clk.Now())) == 1
	})
	if s := summary(); s.Price.Freshness.Kind != market.Fresh || s.Price.Price == nil || s.Price.Price.Hundredths() != 11_800 || int64(*s.Price.ObservedAt) != int64(w.clk.Now()) {
		t.Fatalf("after the change on page 2 the price is %+v, want the page 2 price as a new observation", s.Price)
	}
}
