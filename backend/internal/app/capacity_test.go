package app_test

// Capacity and recovery measurements of the Go backend on PostgreSQL (G06.4). The test is skipped
// unless CAPACITY=1, because a target-size run takes many minutes and is meant to run in a
// resource-limited throwaway container pair: use scripts/capacity.sh. Everything is synthetic: the
// users, the markets, ESI and Discord are controlled servers on loopback, time is a manual clock
// that the scenarios advance, and no external service or production data is involved.
//
// The budgets below were fixed before the first target-size run and are not changed to pass; a
// missed budget fails the test (and is reported in docs/development/testing.md with its evidence).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	alertsdomain "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/capacity"
)

// Budgets (fixed in advance; see the file comment).
const (
	// budgetDeliveryPerSecond is the notification rate the Rust reference reached on PostgreSQL at
	// smoke size (14.5 per second). The old SQLite engine drained the target burst in 925 s.
	budgetDeliveryPerSecond = 14.5
	budgetDrainSeconds      = 925
	// budgetRSSMiB is the peak of the whole Rust test process at the target population (574 MiB,
	// mock servers and bookkeeping included). This harness holds the same things, so the figure is
	// comparable; it is not the service alone.
	budgetRSSMiB = 574
	// budgetAcquireP99 is the longest a database connection may be waited for by 99% of acquires.
	budgetAcquireP99 = 0.5 // seconds
	// budgetReadyP95 and budgetCommandP95 keep ordinary requests responsive while the burst runs.
	budgetReadyP95   = 500 * time.Millisecond
	budgetCommandP95 = time.Second
	// budgetStopSlack is how long past the shutdown timeout a stop may take.
	budgetStopSlack = 2 * time.Second
	// budgetStartSeconds is how long a restart may take to answer readiness at target size.
	budgetStartSeconds = 30
)

func capInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// capPairs reads CAPACITY_CFG, "KEY=VALUE,KEY=VALUE", as configuration overrides (names without the
// EVE_COMPANION__ prefix). The headline run uses none: the shipped defaults.
func capPairs() []string {
	var kv []string
	for _, p := range strings.Split(os.Getenv("CAPACITY_CFG"), ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(p), "="); ok {
			kv = append(kv, k, v)
		}
	}
	return kv
}

type capResults struct {
	reports []*capacity.Report
	raw     map[string]any
	failed  []string
}

// add keeps a finished table and prints it at once, so a run that fails later still shows what it measured.
func (r *capResults) add(rep *capacity.Report) {
	r.reports = append(r.reports, rep)
	fmt.Println(rep.Markdown())
}

func (r *capResults) markdown() string {
	var b strings.Builder
	for _, rep := range r.reports {
		b.WriteString(rep.Markdown())
		b.WriteString("\n")
	}
	return b.String()
}

func dur(d time.Duration) string { return fmt.Sprintf("%.2f s", d.Seconds()) }
func ms(d time.Duration) string  { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }
func mib(kib uint64) string      { return fmt.Sprintf("%.0f MiB", float64(kib)/1024) }

// startApp starts the process and returns how long it took to answer readiness.
func (w *capWorld) startApp() time.Duration {
	w.t.Helper()
	t0 := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, w.cfg, slog.New(slog.NewJSONHandler(w.log, &slog.HandlerOptions{Level: slog.LevelWarn})),
		app.Options{Clock: w.clk, DiscordBaseURL: w.dc.srv.URL, ESIBaseURL: w.esi.srv.URL})
	if err != nil {
		cancel()
		w.t.Fatalf("start: %v", err)
	}
	w.r, w.stop = r, cancel
	w.waitFor("readiness", time.Minute, func() bool { c, _ := w.httpGet("/readyz"); return c == 200 })
	return time.Since(t0)
}

// stopApp cancels the process and returns how long it took to stop.
func (w *capWorld) stopApp() time.Duration {
	w.t.Helper()
	if w.stop == nil {
		return 0
	}
	t0 := time.Now()
	w.stop()
	err := w.r.Wait()
	d := time.Since(t0)
	w.r, w.stop = nil, nil
	if err != nil {
		w.t.Errorf("stop: %v", err)
	}
	return d
}

func (w *capWorld) seedCatalog() {
	w.exec(`INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, 'The Forge', 'the forge')`, forgeRegion)
	w.exec(`INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', $2)`, jita, forgeRegion)
	w.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) SELECT g, 'Item ' || g, 'item ' || g, 1 FROM generate_series(1, $1::int) g`, w.size.markets)
	w.exec(`INSERT INTO accounts_workspaces (workspace_id, created_at) SELECT lpad(to_hex($2::bigint + g), 32, '0'), 1 FROM generate_series(0, $1::int - 1) g`, w.size.users, int64(userBase))
	w.exec(`INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) SELECT $2::bigint + g, lpad(to_hex($2::bigint + g), 32, '0'), 1, $3 FROM generate_series(0, $1::int - 1) g`,
		w.size.users, int64(userBase), int64(start0))
}

// seedAlerts creates every alert through the service, as the Discord command would, from several
// goroutines. Alert k of user u watches market (u*perUser+k) mod markets, so every market is watched
// by alerts of different users and no user watches one market twice.
func (w *capWorld) seedAlerts() (elapsed time.Duration, lat []time.Duration, failures map[string]int) {
	failures = map[string]int{}
	w.t.Helper()
	threshold, err := money.NewPrice(10_000)
	if err != nil {
		w.t.Fatal(err)
	}
	th, err := alertsdomain.AbsoluteThreshold(threshold, alertsdomain.Above)
	if err != nil {
		w.t.Fatal(err)
	}
	type job struct{ u, k int }
	ch := make(chan job)
	var mu sync.Mutex
	var wg sync.WaitGroup
	t0 := time.Now()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				typ := (j.u*w.size.perUser+j.k)%w.size.markets + 1
				c0 := time.Now()
				_, err := w.r.Alerts().Create(context.Background(), w.userID(j.u), alertsapp.Spec{
					Market: market.Market{Region: forgeRegion, Type: id.Type(typ)}, Scope: market.Region(), Side: market.Sell, Threshold: th, Repeat: true})
				d := time.Since(c0)
				mu.Lock()
				lat = append(lat, d)
				if err != nil {
					failures[errChain(err)]++
				}
				mu.Unlock()
			}
		}()
	}
	for u := 0; u < w.size.users; u++ {
		for k := 0; k < w.size.perUser; k++ {
			ch <- job{u, k}
		}
	}
	close(ch)
	wg.Wait()
	return time.Since(t0), lat, failures
}

// errChain renders an error with every cause, which the user-facing messages leave out.
func errChain(err error) string {
	var parts []string
	for ; err != nil; err = errors.Unwrap(err) {
		parts = append(parts, err.Error())
	}
	last := parts[len(parts)-1]
	if len(parts) > 1 {
		return parts[0] + " <- " + last
	}
	return last
}

// rearm moves the first n markets below every threshold and waits until all their alerts are armed
// again, which sends nothing.
func (w *capWorld) rearm(n int) {
	w.t.Helper()
	w.esi.setSell(n, 8_000)
	w.clk.Advance(refresh + time.Minute)
	want := n * w.size.alertsPerMarket()
	w.waitFor("alerts to re-arm", 10*time.Minute, func() bool {
		return w.count(`SELECT COUNT(*) FROM market_alerts_alerts WHERE type_id <= $1 AND phase = 'armed'`, n) == want
	})
}

// cross moves the first n markets above every threshold, past the repeat cooldown, and returns how
// many notifications that must produce.
func (w *capWorld) cross(n int) int {
	w.esi.setSell(n, 12_000)
	w.clk.Advance(31 * time.Minute)
	return n * w.size.alertsPerMarket()
}

// drain waits until every notification of the burst has a final state and returns how long it took.
func (w *capWorld) drained(limit time.Duration, wantFinal int) time.Duration {
	w.t.Helper()
	t0 := time.Now()
	w.waitFor("every notification to reach a final state", limit, func() bool {
		return w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state IN ('sent','failed','suppressed_no_consent','suppressed_blocked','cancelled')`) >= wantFinal
	})
	return time.Since(t0)
}

// settle waits until every notification has a final state and returns how long it took. The clock
// follows the wall, so a recovery that depends on elapsed time takes as long as in service.
func (w *capWorld) settle(limit time.Duration, wantFinal int) time.Duration {
	w.t.Helper()
	t0 := time.Now()
	w.waitFor("every notification to reach a final state", limit, func() bool {
		return w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state IN ('sent','failed','suppressed_no_consent','suppressed_blocked','cancelled')`) >= wantFinal
	})
	return time.Since(t0)
}

// maxCollections is the most order collections one market may have in a phase that lasted wall
// (the clock runs at wall pace) after one jump of the clock past its refresh time: the jump makes
// it due once, and it is due again once per refresh interval of elapsed time.
func maxCollections(wall time.Duration) int64 { return 1 + int64((wall+refresh-1)/refresh) }

func addPhase(rep *capacity.Report, st phaseStats) {
	rep.Add("Wall time", dur(st.Wall))
	if st.Delivered > 0 {
		rep.Add("Messages delivered (distinct Discord requests)", strconv.FormatInt(st.Delivered, 10))
		rep.Add("Delivery rate", fmt.Sprintf("%.1f per second", float64(st.Delivered)/st.Wall.Seconds()))
	}
	rep.Add("ESI requests (orders / history)", fmt.Sprintf("%d / %d", st.OrdersReq, st.HistoryReq))
	rep.Add("Process CPU (harness, ESI and Discord fakes included)", fmt.Sprintf("%s = %.2f cores", dur(st.CPU), st.CPU.Seconds()/st.Wall.Seconds()))
	rep.Add("Resident memory peak sampled / Go heap in use peak", fmt.Sprintf("%s / %.0f MiB", mib(st.RSSMaxKiB), st.HeapMaxMiB))
	rep.Add("Goroutines peak", strconv.Itoa(st.GoroutMax))
	rep.Add("Pool in use: mean / max of limit", fmt.Sprintf("%.1f / %.0f of %.0f", st.PoolInUse.Mean(), st.PoolInUse.Max(), st.PoolMax))
	rep.Add("Pool acquires, total wait, p95 / p99 bucket", fmt.Sprintf("%.0f, %.1f s, <= %s s / <= %s s", st.AcqCount, st.AcqSumSec, fmtBucket(st.AcqP95), fmtBucket(st.AcqP99)))
	rep.Add("Workers active peak", fmt.Sprintf("%.0f", st.WorkersMax))
	rep.Add("Outbox pending peak / deepest Redis stream / Notifications stream peak", fmt.Sprintf("%.0f / %d / %d", st.OutboxMax, st.QueueMax, st.NotifQMax))
	rep.Add("Outbox rows held back by backpressure", fmt.Sprintf("%.0f", st.HeldBack))
	rep.Add("Transactions committed / rolled back / deadlocks / retried (app)", fmt.Sprintf("%d / %d / %d / %.0f", st.XactCommits, st.XactRoll, st.Deadlocks, st.Retries))
	rep.Add("Redis memory peak", fmt.Sprintf("%.1f MiB", st.RedisMaxMiB))
	rep.Add("Database size at the end", fmt.Sprintf("%.0f MiB", st.DBSizeMiB))
	if len(st.Ready) > 0 {
		rep.Add("GET /readyz during the phase: p50 / p95 / max (failures)", fmt.Sprintf("%s / %s / %s (%d)", ms(capacity.Percentile(st.Ready, 50)), ms(capacity.Percentile(st.Ready, 95)), ms(capacity.Percentile(st.Ready, 100)), st.ReadyFail))
	}
	if len(st.Command) > 0 {
		rep.Add("List a user's alerts during the phase: p50 / p95 / max (failures)", fmt.Sprintf("%s / %s / %s (%d)", ms(capacity.Percentile(st.Command, 50)), ms(capacity.Percentile(st.Command, 95)), ms(capacity.Percentile(st.Command, 100)), st.CommandFail))
	}
}

func fmtBucket(v float64) string {
	if v > 1e9 {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func (w *capWorld) workEvidence(rep *capacity.Report) {
	q := func(sql string) string {
		rows, err := w.conn.Query(context.Background(), sql)
		if err != nil {
			return "?"
		}
		defer rows.Close()
		var parts []string
		for rows.Next() {
			var a string
			var n int
			_ = rows.Scan(&a, &n)
			parts = append(parts, fmt.Sprintf("%s=%d", a, n))
		}
		return strings.Join(parts, ", ")
	}
	rep.Add("Outbox rows by status", q(`SELECT status, COUNT(*)::int FROM outbox GROUP BY status ORDER BY status`))
	rep.Add("Job attempts by type and status", q(`SELECT job_type || '/' || status, COUNT(*)::int FROM job_executions GROUP BY 1 ORDER BY 1`))
	rep.Add("Notifications by state", w.notificationStates())
	rep.Add("Alert events by delivery", q(`SELECT delivery, COUNT(*)::int FROM market_alerts_events GROUP BY delivery ORDER BY delivery`))
	rep.Add("Completion guards / dead letters", fmt.Sprintf("%d / %d", w.count(`SELECT COUNT(*) FROM job_completion_guards`), func() int {
		n, _ := w.e.ns.Client.XLen(context.Background(), w.keys.DeadLetter()).Result()
		return int(n)
	}()))
}

func TestCapacityAndRecovery(t *testing.T) {
	if os.Getenv("CAPACITY") != "1" {
		t.Skip("set CAPACITY=1 (see scripts/capacity.sh) to run the target-size capacity and recovery measurements")
	}
	size := capSize{users: capInt("CAPACITY_USERS", 1000), perUser: capInt("CAPACITY_ALERTS_PER_USER", 10), markets: capInt("CAPACITY_MARKETS", 1000), scenarioMarkets: capInt("CAPACITY_SCENARIO_MARKETS", 100)}
	if size.alerts()%size.markets != 0 || size.scenarioMarkets > size.markets {
		t.Fatalf("alerts (%d) must divide evenly over the markets (%d) and the scenario markets (%d) must fit", size.alerts(), size.markets, size.scenarioMarkets)
	}
	e := setup(t)
	clk := clock.NewManual(start0)
	keys, err := jobs.NewKeys(e.ns.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	w := &capWorld{t: t, e: e, clk: clk, size: size, keys: keys, log: &capLog{}, http: &http.Client{Timeout: 3 * time.Second},
		esi: newCapESI(t, clk, size.markets, 8_000), dc: newCapDiscord(t), conn: pgtest.Connect(t, e.db)}
	w.cfg = e.config(t, capPairs()...)
	w.followWall()
	res := &capResults{raw: map[string]any{}}
	t.Cleanup(func() { w.stopApp() })
	fail := func(format string, a ...any) {
		t.Helper()
		msg := fmt.Sprintf(format, a...)
		res.failed = append(res.failed, msg)
		t.Error("BUDGET/CHECK MISSED: " + msg)
	}
	apm := size.alertsPerMarket()
	wantSent := 0

	// Header.
	hdr := capacity.NewReport("Run")
	hdr.Add("Population", fmt.Sprintf("%d users, %d alerts (%d per user), %d markets, %d alerts per market", size.users, size.alerts(), size.perUser, size.markets, apm))
	hdr.Add("Recovery scenarios move", fmt.Sprintf("%d markets (%d alerts per burst)", size.scenarioMarkets, size.scenarioMarkets*apm))
	hdr.Add("Go / OS / CPUs", fmt.Sprintf("%s / %s / %d", runtime.Version(), runtime.GOOS, runtime.NumCPU()))
	hdr.Add("Database pool size / worker concurrency / outbox batch / backpressure limit",
		fmt.Sprintf("%d / %d / %d / %d", w.cfg.Database.MaxConnections, w.cfg.Workers.GlobalConcurrency, w.cfg.Workers.OutboxBatchSize, w.cfg.Workers.BackpressureLimit))
	hdr.Add("Scheduler interval / outbox poll / shutdown timeout", fmt.Sprintf("%s / %s / %s", w.cfg.Workers.SchedulerInterval, w.cfg.Workers.OutboxPollInterval, w.cfg.App.ShutdownTimeout))
	hdr.Add("Config overrides", func() string {
		if s := os.Getenv("CAPACITY_CFG"); s != "" {
			return s
		}
		return "none (shipped defaults)"
	}())
	res.add(hdr)

	// 1. Seed.
	startDur := w.startApp()
	w.seedCatalog()
	base, _ := capacity.ReadProc()
	seedMon := w.startMonitor("seed")
	seedDur, lat, seedFail := w.seedAlerts()
	if len(seedFail) > 0 {
		t.Fatalf("creating alerts through the service failed (budget: none), by cause: %v\nlog tail:\n%s", seedFail, w.log.tail())
	}
	// The first history collection of 1,000 markets is paced by ESI's limit of 100 requests per
	// minute (market-history), so the manual clock runs ten times faster than the wall until every
	// market has its first collection and every alert its first evaluation.
	warmFrom := w.clk.Now()
	lastWarm := time.Now()
	w.waitFor("the first collection of every market and the first evaluation of every alert", 20*time.Minute, func() bool {
		// Ten times the wall pace (the follower adds the first tenth): fast enough to pass the
		// history limit in a minute, slow enough that the snapshots stay fresh.
		now := time.Now()
		w.clk.Advance(9 * now.Sub(lastWarm))
		lastWarm = now
		_, _, hmin, _ := w.esi.since(counts{})
		return w.count(`SELECT COUNT(*) FROM market_alerts_alerts WHERE phase = 'armed'`) == size.alerts() && hmin >= 1
	})
	simWarm := time.Duration(w.clk.Now()-warmFrom) * time.Millisecond
	seedSt := seedMon.stop()
	rep := capacity.NewReport("1. Seed and first collection")
	rep.Add("Start-up to readiness on an empty database", dur(startDur))
	rep.Add("Resident memory before seeding (harness, fakes and application idle)", mib(base.RSSKiB))
	rep.Add("Create alerts through the service (8 callers)", fmt.Sprintf("%s for %d alerts = %.0f per second", dur(seedDur), size.alerts(), float64(size.alerts())/seedDur.Seconds()))
	rep.Add("Create latency p50 / p95 / max", fmt.Sprintf("%s / %s / %s", ms(capacity.Percentile(lat, 50)), ms(capacity.Percentile(lat, 95)), ms(capacity.Percentile(lat, 100))))
	addPhase(rep, seedSt)
	omin, omax, hmin, hmax := w.esi.since(counts{})
	rep.Add("Simulated time the warm-up took (history is limited to 100 requests per minute)", dur(simWarm))
	rep.Add("Order collections per market: min / max; history: min / max", fmt.Sprintf("%d / %d; %d / %d", omin, omax, hmin, hmax))
	rep.Add("Subscriptions (distinct region and type) / total demand holds", fmt.Sprintf("%d / %d", w.count(`SELECT COUNT(*) FROM market_data_subscriptions`), w.count(`SELECT COALESCE(SUM(demand),0)::int FROM market_data_subscriptions`)))
	res.add(rep)
	// An order refresh is due every five simulated minutes whatever the number of alerts, so the
	// count per market is bounded by elapsed simulated time, never by users or alerts.
	maxOrders := int64(1) + int64(simWarm/refresh) + 1
	if omin < 1 || omax > maxOrders || hmin != 1 || hmax != 1 {
		fail("seed: collections per market orders %d..%d (at most %d for %s of simulated time), history %d..%d (want 1)", omin, omax, maxOrders, dur(simWarm), hmin, hmax)
	}
	if n := w.count(`SELECT COUNT(*) FROM job_executions WHERE status = 'dead_lettered'`); n != 0 {
		fail("seed: %d job attempts were dead-lettered during the first collection of %d markets", n, size.markets)
	}
	rep.Add("Job attempts dead-lettered / retried by a rate limit during the warm-up", fmt.Sprintf("%d / %d", w.count(`SELECT COUNT(*) FROM job_executions WHERE status = 'dead_lettered'`), w.count(`SELECT COUNT(*) FROM job_executions WHERE status = 'retry' AND error_category = 'RateLimited'`)))
	seedCounts := w.esi.snapshot()
	if got := w.count(`SELECT COUNT(*) FROM market_data_subscriptions`); got != size.markets {
		fail("seed: %d subscriptions, want one per market (%d)", got, size.markets)
	}
	if w.dc.sent.Load() != 0 {
		fail("seed: %d messages were sent before any price crossed", w.dc.sent.Load())
	}

	// 2. The burst: every alert crosses at once.
	burstMon := w.startMonitor("burst")
	wantSent += w.cross(size.markets)
	drain := w.drained(30*time.Minute, wantSent)
	w.waitFor("every notification to be recorded sent", 5*time.Minute, func() bool {
		return w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`) == wantSent
	})
	burstSt := burstMon.stop()
	dups, distinct := w.dc.duplicates()
	omin, omax, hmin, hmax = w.esi.since(seedCounts)
	rep = capacity.NewReport("2. Burst: every alert crosses at once")
	rep.Add("Alerts crossing / notifications expected", fmt.Sprintf("%d / %d", size.alerts(), wantSent))
	rep.Add("Time until every notification is final", dur(drain))
	addPhase(rep, burstSt)
	rep.Add("Order collections per market during the burst: min / max (at most one per refresh interval after the first)", fmt.Sprintf("%d / %d", omin, omax))
	rep.Add("History collections per market during the burst: min / max (0 expected)", fmt.Sprintf("%d / %d", hmin, hmax))
	rep.Add("Distinct nonces at Discord / duplicate nonces", fmt.Sprintf("%d / %d", distinct, dups))
	rep.Add("Discord requests so far: direct-message channel creations / messages", fmt.Sprintf("%d / %d", w.dc.channelReq.Load(), w.dc.sent.Load()))
	errs, warns, timeouts := w.log.counts()
	rep.Add("Log records: errors / warnings / pool acquire timeouts", fmt.Sprintf("%d / %d / %d", errs, warns, timeouts))
	w.workEvidence(rep)
	res.add(rep)
	rate := float64(wantSent) / drain.Seconds()
	switch {
	case dups != 0 || distinct != wantSent:
		fail("burst: %d distinct nonces (%d duplicates), want exactly %d once each", distinct, dups, wantSent)
	}
	if omin < 1 || omax > maxCollections(burstSt.Wall) || hmin != 0 || hmax != 0 {
		fail("burst: collections per market orders %d..%d (at most %d in %s), history %d..%d (want 0)", omin, omax, maxCollections(burstSt.Wall), dur(burstSt.Wall), hmin, hmax)
	}
	if size.alerts() >= 5_000 && (rate < budgetDeliveryPerSecond || drain.Seconds() > budgetDrainSeconds) {
		fail("burst: %.1f per second, drained in %.0f s; budget is at least %.1f per second and at most %d s", rate, drain.Seconds(), budgetDeliveryPerSecond, budgetDrainSeconds)
	}
	if mibPeak := float64(burstSt.RSSMaxKiB) / 1024; mibPeak > budgetRSSMiB {
		fail("burst: peak resident memory %.0f MiB exceeds %d MiB", mibPeak, budgetRSSMiB)
	}
	if burstSt.AcqP99 > budgetAcquireP99 || timeouts > 0 || burstSt.Deadlocks > 0 {
		fail("burst: pool p99 acquire <= %s s (budget %.1f s), acquire timeouts %d, deadlocks %d", fmtBucket(burstSt.AcqP99), budgetAcquireP99, timeouts, burstSt.Deadlocks)
	}
	if p := capacity.Percentile(burstSt.Ready, 95); p > budgetReadyP95 || burstSt.ReadyFail > 0 {
		fail("burst: /readyz p95 %s (budget %s), %d failures", ms(p), budgetReadyP95, burstSt.ReadyFail)
	}
	if p := capacity.Percentile(burstSt.Command, 95); p > budgetCommandP95 || burstSt.CommandFail > 0 {
		fail("burst: list p95 %s (budget %s), %d failures", ms(p), budgetCommandP95, burstSt.CommandFail)
	}
	if limit := float64(w.cfg.Workers.BackpressureLimit + uint64(w.cfg.Workers.OutboxBatchSize)); float64(burstSt.NotifQMax) > limit {
		fail("burst: Notifications stream reached %d, above the backpressure limit plus one batch (%.0f)", burstSt.NotifQMax, limit)
	}
	if uint64(wantSent) > w.cfg.Workers.BackpressureLimit && burstSt.HeldBack == 0 {
		fail("burst: %d notifications exceed the backpressure limit but nothing was held back", wantSent)
	}

	// 3. A refresh with unchanged prices: one collection per market, nothing sent.
	steadyMon := w.startMonitor("refresh")
	beforeRefresh := w.esi.snapshot()
	w.clk.Advance(refresh + time.Minute)
	w.waitFor("a collection of every market", 10*time.Minute, func() bool { o, _, _, _ := w.esi.since(beforeRefresh); return o >= 1 })
	time.Sleep(3 * time.Second) // let the evaluations that follow settle
	steadySt := steadyMon.stop()
	omin, omax, _, _ = w.esi.since(beforeRefresh)
	rep = capacity.NewReport("3. Refresh with unchanged prices")
	addPhase(rep, steadySt)
	rep.Add("Order collections per market during the refresh: min / max", fmt.Sprintf("%d / %d", omin, omax))
	res.add(rep)
	if omin < 1 || omax > maxCollections(steadySt.Wall) || steadySt.Delivered != 0 {
		fail("refresh: collections per market %d..%d (at most %d), messages sent %d (want 0)", omin, omax, maxCollections(steadySt.Wall), steadySt.Delivered)
	}

	skip := func(n string) bool { // CAPACITY_SKIP="4,5" leaves scenarios out while a run is being investigated
		for _, x := range strings.Split(os.Getenv("CAPACITY_SKIP"), ",") {
			if strings.TrimSpace(x) == n {
				return true
			}
		}
		return false
	}
	// 4 and 5. A graceful stop in the middle of a burst, then a stop with Redis wiped.
	nScn := size.scenarioMarkets
	for _, sc := range []struct {
		name  string
		wipe  bool
		title string
	}{{"shutdown", false, "4. Graceful stop in the middle of a burst, then restart"}, {"redis", true, "5. Stop in the middle of a burst, Redis wiped, restart"}} {
		if skip(map[bool]string{false: "4", true: "5"}[sc.wipe]) {
			continue
		}
		w.rearm(nScn)
		goBefore := runtime.NumGoroutine()
		before := w.dc.sent.Load()
		want := w.cross(nScn)
		wantSent += want
		w.waitFor("a third of the burst to be delivered", 10*time.Minute, func() bool { return w.dc.sent.Load()-before >= int64(want/3) })
		deliveredAtStop := w.dc.sent.Load() - before
		stopDur := w.stopApp()
		inFlight := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sending'`)
		pendingAtStop := w.count(`SELECT COUNT(*) FROM outbox WHERE status <> 'published'`)
		var redisKeys int
		if sc.wipe {
			ctx := context.Background()
			redisKeys = int(w.e.ns.Client.DBSize(ctx).Val())
			w.e.ns.Wipe(ctx)
		}
		goAfterStop := runtime.NumGoroutine()
		restart := w.startApp()
		recov := w.settle(15*time.Minute, wantSent)
		w.waitFor("every notification to be recorded", 5*time.Minute, func() bool {
			return w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state IN ('sent','failed')`) >= wantSent
		})
		dups, distinct = w.dc.duplicates()
		rep = capacity.NewReport(sc.title)
		rep.Add("Burst size", strconv.Itoa(want))
		rep.Add("Delivered when the stop began", strconv.FormatInt(deliveredAtStop, 10))
		rep.Add("Time to stop (shutdown timeout "+w.cfg.App.ShutdownTimeout.String()+")", dur(stopDur))
		rep.Add("Rows left 'sending' / outbox rows not yet published at the stop", fmt.Sprintf("%d / %d", inFlight, pendingAtStop))
		if sc.wipe {
			rep.Add("Redis keys wiped", strconv.Itoa(redisKeys))
		}
		rep.Add("Goroutines before the burst / after the stop", fmt.Sprintf("%d / %d", goBefore, goAfterStop))
		rep.Add("Restart to readiness", dur(restart))
		rep.Add("Time from restart until every notification is final", dur(recov))
		rep.Add("Distinct nonces at Discord (all bursts so far, expected) / duplicates", fmt.Sprintf("%d (%d) / %d", distinct, wantSent, dups))
		rep.Add("Notifications by state", w.notificationStates())
		res.add(rep)
		if dups != 0 || distinct != wantSent {
			fail("%s: %d distinct nonces (%d duplicates), want exactly %d once each", sc.name, distinct, dups, wantSent)
		}
		if stopDur > w.cfg.App.ShutdownTimeout+budgetStopSlack {
			fail("%s: stopping took %s, more than the shutdown timeout %s plus %s", sc.name, dur(stopDur), w.cfg.App.ShutdownTimeout, budgetStopSlack)
		}
		if restart.Seconds() > budgetStartSeconds {
			fail("%s: restart took %s, budget %d s", sc.name, dur(restart), budgetStartSeconds)
		}
		if n := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`); n != wantSent {
			fail("%s: %d notifications sent, want %d", sc.name, n, wantSent)
		}
	}

	// 6 and 7. Discord unavailable (the REST outage standing in for gateway loss; the Go build has
	// no gateway connection), then a Discord rate limit. The manual clock runs at wall pace, so the
	// retry back-off is the one in service.
	outage := time.Duration(capInt("CAPACITY_OUTAGE_SECS", 90)) * time.Second
	if size.alerts() < 5_000 {
		outage = 15 * time.Second
	}
	for _, sc := range []struct {
		mode  int32
		title string
	}{{dc503, "6. Discord unavailable (HTTP 503) during a burst"}, {dcLimited, "7. Discord rate limit (HTTP 429, Retry-After 1 s) during a burst"}} {
		if skip(map[int32]string{dc503: "6", dcLimited: "7"}[sc.mode]) {
			continue
		}
		w.rearm(nScn)
		before := w.dc.sent.Load()
		failedPrev := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed'`)
		want := w.cross(nScn)
		wantSent += want
		rej0 := w.dc.rejected.Load()
		o0 := time.Now()
		var beforeOutage int64
		if sc.mode == dc503 {
			w.waitFor("a fifth of the burst to be delivered", 10*time.Minute, func() bool { return w.dc.sent.Load()-before >= int64(want/5) })
			beforeOutage = w.dc.sent.Load() - before
			w.dc.mode.Store(sc.mode)
			o0 = time.Now()
			time.Sleep(outage)
		} else {
			w.dc.mode.Store(sc.mode)
		}
		rec0 := time.Now()
		if sc.mode == dc503 {
			rejected503 := w.dc.rejected.Load() - rej0
			stateDuring := w.notificationStates()
			w.dc.mode.Store(dcOK)
			w.settle(15*time.Minute, wantSent)
			dups, distinct = w.dc.duplicates()
			sent := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`)
			failedAll := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed'`)
			failed := failedAll - failedPrev
			rep = capacity.NewReport(sc.title)
			rep.Add("Burst size / delivered before the outage", fmt.Sprintf("%d / %d", want, beforeOutage))
			rep.Add("Outage length (wall) / requests Discord turned away", fmt.Sprintf("%s / %d (%.0f per second)", dur(outage), rejected503, float64(rejected503)/outage.Seconds()))
			rep.Add("Notification states at the end of the outage", stateDuring)
			rep.Add("Time to settle after recovery", dur(time.Since(rec0)))
			rep.Add("Sent (cumulative) / failed in this burst", fmt.Sprintf("%d / %d", sent, failed))
			rep.Add("Distinct nonces at Discord / repeated nonces", fmt.Sprintf("%d / %d", distinct, dups))
			rep.Add("Failed notifications by last error", w.failedErrors())
			res.add(rep)
			if dups != 0 {
				fail("%s: %d repeated nonces", sc.title, dups)
			}
			if sent+failedAll != wantSent {
				fail("%s: sent %d + failed %d != expected %d (lost work)", sc.title, sent, failedAll, wantSent)
			}
			if failed != 0 {
				res.failed = append(res.failed, fmt.Sprintf("%s: %d of %d notifications ended 'failed' because a %s outage outlasted the retry schedule", sc.title, failed, want, dur(outage)))
				t.Logf("FINDING: %s: %d notifications ended 'failed'", sc.title, failed)
			}
			continue
		}
		settle := w.settle(15*time.Minute, wantSent)
		rejected := w.dc.rejected.Load() - rej0
		dups, distinct = w.dc.duplicates()
		sent := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`)
		failedAll := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed'`)
		failed := failedAll - failedPrev
		rep = capacity.NewReport(sc.title)
		rep.Add("Burst size / Discord's limit", fmt.Sprintf("%d / %d messages per second", want, w.dc.limit))
		rep.Add("Time until every notification is final / requests turned away with 429", fmt.Sprintf("%s / %d", dur(time.Since(o0)), rejected))
		rep.Add("Effective rate while limited", fmt.Sprintf("%.1f per second", float64(want)/settle.Seconds()))
		rep.Add("Sent (cumulative) / failed in this burst", fmt.Sprintf("%d / %d", sent, failed))
		rep.Add("Distinct nonces at Discord / repeated nonces", fmt.Sprintf("%d / %d", distinct, dups))
		rep.Add("Failed notifications by last error", w.failedErrors())
		res.add(rep)
		w.dc.mode.Store(dcOK)
		if dups != 0 {
			fail("%s: %d repeated nonces", sc.title, dups)
		}
		if sent+failedAll != wantSent {
			fail("%s: sent %d + failed %d != expected %d (lost work)", sc.title, sent, failedAll, wantSent)
		}
		if failed != 0 {
			res.failed = append(res.failed, fmt.Sprintf("%s: %d of %d notifications ended 'failed' under a %d per second limit", sc.title, failed, want, w.dc.limit))
			t.Logf("FINDING: %s: %d notifications ended 'failed'", sc.title, failed)
		}
	}

	// 8. Cancellation with a send whose answer never arrives.
	w.rearm(nScn)
	{
		n := min(nScn, 20)
		failedBefore := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed'`)
		w.dc.mode.Store(dcLostAck)
		want := w.cross(n)
		wantSent += want
		w.waitFor("sends to be left waiting for an answer", 5*time.Minute, func() bool { return w.dc.hung.Load() >= 4 })
		hungAtStop := w.dc.hung.Load()
		stopDur := w.stopApp()
		w.dc.mode.Store(dcOK)
		w.dc.releaseHung()
		sendingAtStop := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sending'`)
		restart := w.startApp()
		w.clk.Advance(5 * time.Minute) // past the worker timeout, so the unfinished claims are redelivered
		w.settle(15*time.Minute, wantSent)
		dups, distinct = w.dc.duplicates()
		unconfirmed := w.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'failed' AND last_error = 'unconfirmed'`)
		rep = capacity.NewReport("8. Cancellation while sends wait for an answer")
		rep.Add("Burst size / sends recorded by Discord whose answer never came", fmt.Sprintf("%d / %d", want, hungAtStop))
		rep.Add("Time to stop (shutdown timeout "+w.cfg.App.ShutdownTimeout.String()+")", dur(stopDur))
		rep.Add("Rows left 'sending' at the stop", strconv.Itoa(sendingAtStop))
		rep.Add("Restart to readiness", dur(restart))
		rep.Add("Settled as 'failed/unconfirmed'", strconv.Itoa(unconfirmed))
		rep.Add("Distinct nonces at Discord (expected) / repeated nonces (the sends whose answer was lost, sent again with the same nonce)", fmt.Sprintf("%d (%d) / %d", distinct, wantSent-failedBefore, dups))
		rep.Add("Notifications by state", w.notificationStates())
		res.add(rep)
		if int64(dups) > hungAtStop {
			fail("cancellation: %d repeated nonces for %d sends whose answer was lost", dups, hungAtStop)
		}
		if distinct != wantSent-failedBefore {
			fail("cancellation: %d distinct nonces at Discord, want %d (every notification once)", distinct, wantSent-failedBefore)
		}
		if stopDur > w.cfg.App.ShutdownTimeout+budgetStopSlack {
			fail("cancellation: stopping took %s, more than the shutdown timeout %s plus %s", dur(stopDur), w.cfg.App.ShutdownTimeout, budgetStopSlack)
		}
	}

	// Results.
	final := capacity.NewReport("Final state")
	w.workEvidence(final)
	peak, _ := capacity.ReadProc()
	final.Add("Peak resident memory of the whole run (VmHWM)", mib(peak.PeakKiB))
	final.Add("Log records: errors / warnings / pool acquire timeouts", func() string { a, b, c := w.log.counts(); return fmt.Sprintf("%d / %d / %d", a, b, c) }())
	res.add(final)
	for _, r := range res.reports {
		if err := r.Check(); err != nil {
			t.Errorf("results are not publishable: %v", err)
		}
	}
	md := res.markdown()
	if len(res.failed) > 0 {
		fmt.Println("==== MISSED BUDGETS AND FINDINGS ====")
		for _, f := range res.failed {
			fmt.Println("- " + f)
		}
	}
	if out := os.Getenv("CAPACITY_OUT"); out != "" {
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(out, "results.md"), []byte(md), 0o644)
		raw, _ := json.MarshalIndent(map[string]any{"missed": res.failed, "peakRSSKiB": peak.PeakKiB}, "", "  ")
		_ = os.WriteFile(filepath.Join(out, "results.json"), raw, 0o644)
	}
}

// capWait scales a wait limit down for the small smoke population so a stuck run fails quickly.
func capWait(s capSize, full time.Duration) time.Duration {
	if s.alerts() >= 5_000 {
		return full
	}
	return min(full, 6*time.Minute)
}

// failedErrors lists the failed notifications by their last error.
func (w *capWorld) failedErrors() string {
	rows, err := w.conn.Query(context.Background(), `SELECT COALESCE(last_error,'-') || '=' || COUNT(*)::text FROM market_alerts_notifications WHERE state = 'failed' GROUP BY last_error ORDER BY 1`)
	if err != nil {
		return "?"
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, ", ")
}
