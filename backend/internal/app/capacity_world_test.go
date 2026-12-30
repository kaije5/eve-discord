package app_test

// The measuring half of the capacity and recovery harness (G06.4, docs/development/testing.md,
// "Capacity and recovery measurements"): controlled ESI and Discord servers that count what reaches
// them, and a monitor that samples the process, the connection pool, the queues and the database
// while a phase runs. The scenarios are in capacity_test.go. Nothing here is a production path.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/testkit/capacity"
)

// capESI serves any number of markets of one region. Every type has its own best ask and version,
// so a scenario can move some markets and leave the rest unchanged (answered 304).
type capESI struct {
	clk *clock.Manual
	srv *httptest.Server

	mu       sync.Mutex
	sell     []int64
	version  []int
	orders   []int64 // requests per type, index type-1
	history  []int64
	totalOrd atomic.Int64
	totalHis atomic.Int64
}

func newCapESI(t *testing.T, clk *clock.Manual, markets int, sell int64) *capESI {
	t.Helper()
	f := &capESI{clk: clk, sell: make([]int64, markets), version: make([]int, markets), orders: make([]int64, markets), history: make([]int64, markets)}
	for i := range f.sell {
		f.sell[i], f.version[i] = sell, 1
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

// setSell moves the best ask of types 1..upTo.
func (f *capESI) setSell(upTo int, sell int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < upTo && i < len(f.sell); i++ {
		f.sell[i] = sell
		f.version[i]++
	}
}

// counts is a copy of the per-type request counters.
type counts struct{ orders, history []int64 }

func (f *capESI) snapshot() counts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return counts{orders: append([]int64(nil), f.orders...), history: append([]int64(nil), f.history...)}
}

// since returns the lowest and highest number of order and history requests any single type has
// received since before. One collection per region and type means the lowest and highest are equal.
func (f *capESI) since(before counts) (ordMin, ordMax, hisMin, hisMax int64) {
	now := f.snapshot()
	ordMin, hisMin = 1<<62, 1<<62
	for i := range now.orders {
		o, h := now.orders[i], now.history[i]
		if before.orders != nil {
			o, h = o-before.orders[i], h-before.history[i]
		}
		ordMin, ordMax = min(ordMin, o), max(ordMax, o)
		hisMin, hisMax = min(hisMin, h), max(hisMax, h)
	}
	return
}

func (f *capESI) handle(w http.ResponseWriter, r *http.Request) {
	typ, err := strconv.Atoi(r.URL.Query().Get("type_id"))
	if err != nil || typ < 1 || typ > len(f.sell) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i := typ - 1
	now := time.UnixMilli(int64(f.clk.Now())).UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	// Orders are valid for the refresh interval, history for most of a day, as the real service does.
	if strings.Contains(r.URL.Path, "/history") {
		h.Set("Expires", now.Add(23*time.Hour).Format(http.TimeFormat))
	} else {
		h.Set("Expires", now.Add(refresh).Format(http.TimeFormat))
	}
	h.Set("X-Pages", "1")
	switch {
	case strings.Contains(r.URL.Path, "/orders"):
		f.orders[i]++
		f.totalOrd.Add(1)
		etag := fmt.Sprintf(`"v%d"`, f.version[i])
		h.Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		sell := f.sell[i]
		order := func(n int, buy bool, price int64) string {
			return fmt.Sprintf(`{"duration":90,"is_buy_order":%t,"issued":"2026-12-29T10:00:00Z","location_id":%d,"min_volume":1,"order_id":%d,"price":%s,"range":"region","system_id":30000142,"type_id":%d,"volume_remain":1000,"volume_total":1000}`,
				buy, jita, n, isk(price), typ)
		}
		fmt.Fprintf(w, "[%s,%s,%s,%s]", order(1, false, sell), order(2, false, sell+500), order(3, true, 9_000), order(4, true, 8_900))
	case strings.Contains(r.URL.Path, "/history"):
		f.history[i]++
		f.totalHis.Add(1)
		h.Set("ETag", `"history"`)
		var days []string
		for k := 1; k <= 10; k++ {
			days = append(days, fmt.Sprintf(`{"average":100.00,"date":%q,"highest":110.00,"lowest":90.00,"order_count":50,"volume":1000}`, now.AddDate(0, 0, -k).Format("2006-01-02")))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(days, ","))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Discord modes.
const (
	dcOK      int32 = iota
	dc503           // server error, nothing recorded
	dcLimited       // at most limit messages per wall-clock second; the rest get 429 with Retry-After
	dcLostAck       // the message is recorded and the answer never arrives
)

// capDiscord accepts private messages instantly and records them by nonce.
type capDiscord struct {
	srv  *httptest.Server
	mode atomic.Int32

	sent       atomic.Int64 // message requests recorded
	rejected   atomic.Int64 // answered 503 or 429
	hung       atomic.Int64 // requests left hanging
	channelReq atomic.Int64
	release    chan struct{} // closed to let hung requests go
	relOnce    sync.Once

	mu     sync.Mutex
	nonces map[string]int
	dups   int // requests whose nonce had been seen before (Discord collapses them when it is enforced)
	limit  int
	winSec int64
	winN   int
}

func newCapDiscord(t *testing.T) *capDiscord {
	t.Helper()
	d := &capDiscord{nonces: map[string]int{}, release: make(chan struct{}), limit: capInt("CAPACITY_DISCORD_LIMIT", 25)}
	d.srv = httptest.NewServer(http.HandlerFunc(d.handle))
	t.Cleanup(func() { d.releaseHung(); d.srv.Close() })
	return d
}

func (d *capDiscord) releaseHung() { d.relOnce.Do(func() { close(d.release) }) }

func (d *capDiscord) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/users/@me/channels" {
		d.channelReq.Add(1)
		var b struct {
			Recipient string `json:"recipient_id"`
		}
		_ = json.Unmarshal(raw, &b)
		fmt.Fprintf(w, `{"id":"5%s"}`, b.Recipient)
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/messages") {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch d.mode.Load() {
	case dc503:
		d.rejected.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"unavailable","code":0}`))
		return
	case dcLimited:
		d.mu.Lock()
		if sec := time.Now().Unix(); sec != d.winSec {
			d.winSec, d.winN = sec, 0
		}
		d.winN++
		over := d.winN > d.limit
		d.mu.Unlock()
		if over {
			d.rejected.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"You are being rate limited.","retry_after":1.0,"global":false}`))
			return
		}
	}
	var b struct {
		Nonce string `json:"nonce"`
	}
	_ = json.Unmarshal(raw, &b)
	d.mu.Lock()
	d.nonces[b.Nonce]++
	repeat := d.nonces[b.Nonce] > 1
	if repeat {
		d.dups++
	}
	d.mu.Unlock()
	if !repeat {
		d.sent.Add(1) // a repeated nonce is not a second message: Discord returns the first
	}
	if d.mode.Load() == dcLostAck && !repeat {
		d.hung.Add(1)
		select {
		case <-d.release:
		case <-r.Context().Done():
		}
		return
	}
	_, _ = w.Write([]byte(`{"id":"901"}`))
}

// duplicates is how many nonces reached Discord more than once; distinct is how many nonces arrived.
func (d *capDiscord) duplicates() (dups, distinct int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dups, len(d.nonces)
}

// phaseStats is what the monitor learned about one phase.
type phaseStats struct {
	Name        string
	Wall        time.Duration
	CPU         time.Duration
	RSSMaxKiB   uint64
	HeapMaxMiB  float64
	GoroutMax   int
	PoolInUse   capacity.Series
	PoolMax     float64
	OutboxMax   float64
	QueueMax    int64 // deepest Redis stream
	NotifQMax   int64 // Notifications stream
	HeldBack    float64
	AcqCount    float64
	AcqSumSec   float64
	AcqP95      float64
	AcqP99      float64
	WorkersMax  float64
	Retries     float64
	Rollbacks   float64
	Delivered   int64
	OrdersReq   int64
	HistoryReq  int64
	XactCommits int64
	XactRoll    int64
	Deadlocks   int64
	RedisMaxMiB float64
	DBSizeMiB   float64
	Ready       []time.Duration
	Command     []time.Duration
	ReadyFail   int
	CommandFail int
}

// monitor samples a running phase every 200 ms. It reads the process, /metrics, Redis and the
// database; it never writes.
type monitor struct {
	w      *capWorld
	stopCh chan struct{}
	done   chan struct{}
	mu     sync.Mutex
	st     phaseStats

	t0               time.Time
	cpu0             time.Duration
	m0               map[string]float64
	ord0, his0, del0 int64
	xc0, xr0, dl0    int64
}

func (w *capWorld) startMonitor(name string) *monitor {
	m := &monitor{w: w, stopCh: make(chan struct{}), done: make(chan struct{})}
	m.t0 = time.Now()
	if p, err := capacity.ReadProc(); err == nil {
		m.cpu0 = p.CPU
	}
	m.m0 = w.scrape()
	m.ord0, m.his0, m.del0 = w.esi.totalOrd.Load(), w.esi.totalHis.Load(), w.dc.sent.Load()
	m.xc0, m.xr0, m.dl0, _ = w.dbCounters()
	m.st.Name = name
	go m.loop()
	return m
}

func (m *monitor) loop() {
	defer close(m.done)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	n := 0
	for {
		select {
		case <-m.stopCh:
			return
		case <-tick.C:
		}
		n++
		m.sample(n%5 == 0)
	}
}

func (m *monitor) sample(probe bool) {
	w := m.w
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, err := capacity.ReadProc(); err == nil {
		m.st.RSSMaxKiB = max(m.st.RSSMaxKiB, p.RSSKiB)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m.st.HeapMaxMiB = max(m.st.HeapMaxMiB, float64(ms.HeapInuse)/(1<<20))
	m.st.GoroutMax = max(m.st.GoroutMax, runtime.NumGoroutine())
	cur := w.scrape()
	if v, ok := cur[`db_pool_connections{state="in_use"}`]; ok {
		m.st.PoolInUse.Add(v)
	}
	m.st.PoolMax = cur["db_pool_max_connections"]
	m.st.OutboxMax = max(m.st.OutboxMax, cur["outbox_pending"])
	m.st.WorkersMax = max(m.st.WorkersMax, cur["workers_active"])
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, q := range jobs.AllQueues {
		if n, err := w.e.ns.Client.XLen(ctx, w.keys.Stream(q)).Result(); err == nil {
			m.st.QueueMax = max(m.st.QueueMax, n)
			if q == jobs.Notifications {
				m.st.NotifQMax = max(m.st.NotifQMax, n)
			}
		}
	}
	if info, err := w.e.ns.Client.Info(ctx, "memory").Result(); err == nil {
		for _, line := range strings.Split(info, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "used_memory:"); ok {
				if b, err := strconv.ParseFloat(v, 64); err == nil {
					m.st.RedisMaxMiB = max(m.st.RedisMaxMiB, b/(1<<20))
				}
			}
		}
	}
	if probe && w.r != nil {
		t := time.Now()
		if code, _ := w.httpGet("/readyz"); code == 200 {
			m.st.Ready = append(m.st.Ready, time.Since(t))
		} else {
			m.st.ReadyFail++
		}
		// A read the list command makes: the nearest thing to command latency without Discord.
		t = time.Now()
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, err := w.r.Alerts().List(cctx, w.userID(int(t.UnixNano()%int64(w.size.users)))); err == nil {
			m.st.Command = append(m.st.Command, time.Since(t))
		} else {
			m.st.CommandFail++
		}
		ccancel()
	}
}

func (m *monitor) stop() phaseStats {
	close(m.stopCh)
	<-m.done
	m.sample(true)
	w := m.w
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st
	st.Wall = time.Since(m.t0)
	if p, err := capacity.ReadProc(); err == nil {
		st.CPU = p.CPU - m.cpu0
	}
	cur := w.scrape()
	st.AcqCount = cur["db_acquire_duration_seconds_count"] - m.m0["db_acquire_duration_seconds_count"]
	st.AcqSumSec = cur["db_acquire_duration_seconds_sum"] - m.m0["db_acquire_duration_seconds_sum"]
	st.AcqP95 = capacity.HistogramQuantile(m.m0, cur, "db_acquire_duration_seconds", 0.95)
	st.AcqP99 = capacity.HistogramQuantile(m.m0, cur, "db_acquire_duration_seconds", 0.99)
	st.HeldBack = cur[`outbox_dispatch_total{result="held_back"}`] - m.m0[`outbox_dispatch_total{result="held_back"}`]
	st.Retries = cur["db_transaction_retries_total"] - m.m0["db_transaction_retries_total"]
	for _, c := range []string{"serialization_failure", "deadlock", "lock_timeout"} {
		k := fmt.Sprintf(`db_transaction_rollbacks_total{cause="%s"}`, c)
		st.Rollbacks += cur[k] - m.m0[k]
	}
	st.Delivered = w.dc.sent.Load() - m.del0
	st.OrdersReq = w.esi.totalOrd.Load() - m.ord0
	st.HistoryReq = w.esi.totalHis.Load() - m.his0
	xc, xr, dl, size := w.dbCounters()
	st.XactCommits, st.XactRoll, st.Deadlocks, st.DBSizeMiB = xc-m.xc0, xr-m.xr0, dl-m.dl0, float64(size)/(1<<20)
	return st
}

// capSize is the population of one run.
type capSize struct {
	users, perUser, markets int
	scenarioMarkets         int // markets moved in the recovery scenarios; their alerts are the burst
}

func (s capSize) alerts() int { return s.users * s.perUser }

// alertsPerMarket is how many alerts watch one market.
func (s capSize) alertsPerMarket() int { return s.alerts() / s.markets }

// capWorld is one disposable PostgreSQL database, one Redis namespace, a controlled ESI and Discord
// and the application under test.
type capWorld struct {
	t    *testing.T
	e    env
	clk  *clock.Manual
	esi  *capESI
	dc   *capDiscord
	conn *pgx.Conn
	keys jobs.Keys
	size capSize
	log  *capLog
	cfg  *config.Config
	r    *app.Running
	stop context.CancelFunc
	http *http.Client
}

// userID is the Discord user of seeded user index i.
func (w *capWorld) userID(i int) id.DiscordUser { return id.NewDiscordUser(userBase + uint64(i)) }

const userBase = 1_000_000

func (w *capWorld) scrape() map[string]float64 {
	if w.r == nil {
		return map[string]float64{}
	}
	code, body := w.httpGet("/metrics")
	if code != 200 {
		return map[string]float64{}
	}
	return capacity.ParseMetrics(body)
}

func (w *capWorld) httpGet(path string) (int, string) {
	r := w.r
	if r == nil {
		return 0, ""
	}
	resp, err := w.http.Get("http://" + r.Addr().String() + path)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// dbCounters reads the server's own counters for this database: committed and rolled-back
// transactions, deadlocks and the size.
func (w *capWorld) dbCounters() (commits, rollbacks, deadlocks, size int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = w.conn.QueryRow(ctx, `SELECT xact_commit, xact_rollback, deadlocks, pg_database_size(current_database()) FROM pg_stat_database WHERE datname = current_database()`).
		Scan(&commits, &rollbacks, &deadlocks, &size)
	return
}

func (w *capWorld) count(q string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *capWorld) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		w.t.Fatalf("%s: %v", q, err)
	}
}

// waitFor polls a condition on the real clock and fails with the delivery states and the log tail
// when it does not hold in time.
func (w *capWorld) waitFor(what string, limit time.Duration, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(capWait(w.size, limit))
	nextTrace := time.Now().Add(15 * time.Second)
	for !cond() {
		if os.Getenv("CAPACITY_TRACE") == "1" && time.Now().After(nextTrace) {
			nextTrace = time.Now().Add(15 * time.Second)
			fmt.Printf("trace: waiting for %s: sent=%d %s | %s | %s\n", what, w.dc.sent.Load(), w.notificationStates(), strings.ReplaceAll(w.diag(), "\n", " | "), w.queueTrace())
		}
		if time.Now().After(deadline) {
			logs := w.log.tail()
			w.t.Fatalf("timed out after %v waiting for %s\nsent=%d notifications: %s\n%s\n%s\nlog tail:\n%s", limit, what, w.dc.sent.Load(), w.notificationStates(), w.diag(), w.queueTrace(), logs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (w *capWorld) notificationStates() string {
	rows, err := w.conn.Query(context.Background(), `SELECT state, COUNT(*) FROM market_alerts_notifications GROUP BY state ORDER BY state`)
	if err != nil {
		return "?"
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		var n int
		_ = rows.Scan(&s, &n)
		out = append(out, fmt.Sprintf("%s=%d", s, n))
	}
	return strings.Join(out, " ")
}

// capLog keeps the end of the log and counts the lines that matter, so a run of hundreds of
// thousands of records does not grow memory and distort the measurement.
type capLog struct {
	mu       sync.Mutex
	buf      []byte
	errors   int
	timeouts int // "timed out waiting for a database connection"
	warnings int
}

func (l *capLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := string(p)
	switch {
	case strings.Contains(s, `"level":"ERROR"`):
		l.errors++
	case strings.Contains(s, `"level":"WARN"`):
		l.warnings++
	}
	if strings.Contains(s, "timed out waiting for a database connection") {
		l.timeouts++
	}
	l.buf = append(l.buf, p...)
	if len(l.buf) > 8192 {
		l.buf = append([]byte(nil), l.buf[len(l.buf)-4096:]...)
	}
	return len(p), nil
}

func (l *capLog) tail() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf)
}

func (l *capLog) counts() (errors, warnings, timeouts int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.errors, l.warnings, l.timeouts
}

// diag summarises the durable state when a wait times out.
func (w *capWorld) diag() string {
	one := func(q string) string {
		rows, err := w.conn.Query(context.Background(), q)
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
		return strings.Join(parts, " ")
	}
	return fmt.Sprintf("alerts by phase: %s\noutbox: %s\nexecutions: %s\nESI orders=%d history=%d",
		one(`SELECT phase, COUNT(*)::int FROM market_alerts_alerts GROUP BY phase`),
		one(`SELECT status, COUNT(*)::int FROM outbox GROUP BY status`),
		one(`SELECT job_type || '/' || status, COUNT(*)::int FROM job_executions GROUP BY 1 ORDER BY 1`),
		w.esi.totalOrd.Load(), w.esi.totalHis.Load())
}

// followWall lets the manual clock run at the pace of the wall clock until the test ends, as the
// system clock does in service. The scenarios add jumps on top of it. Without it nothing that
// depends on elapsed time (retry back-off, reclaiming idle messages, ESI's per-minute limits) would
// ever happen.
func (w *capWorld) followWall() {
	stop := make(chan struct{})
	w.t.Cleanup(func() { close(stop) })
	go func() {
		last := time.Now()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				now := time.Now()
				w.clk.Advance(now.Sub(last))
				last = now
			}
		}
	}()
}

// queueTrace shows what the workers and the queues are doing, for CAPACITY_TRACE.
func (w *capWorld) queueTrace() string {
	m := w.scrape()
	var out []string
	for _, k := range []string{"workers_active", "jobs_queued_total", "jobs_completed_total", "jobs_duplicate_total", "outbox_pending", `job_incidents_total{cause="timeout"}`, `job_incidents_total{cause="lease_lost"}`, `job_incidents_total{cause="handler_not_stopped"}`, `jobs_failed_total{outcome="retry"}`} {
		out = append(out, fmt.Sprintf("%s=%.0f", k, m[k]))
	}
	ctx := context.Background()
	for _, q := range jobs.AllQueues {
		n, _ := w.e.ns.Client.XLen(ctx, w.keys.Stream(q)).Result()
		pend, _ := w.e.ns.Client.XPending(ctx, w.keys.Stream(q), "workers").Result()
		if n > 0 || (pend != nil && pend.Count > 0) {
			out = append(out, fmt.Sprintf("%s:len=%d,pending=%d", q, n, func() int64 {
				if pend == nil {
					return 0
				}
				return pend.Count
			}()))
		}
	}
	for _, q := range jobs.AllQueues {
		ext, _ := w.e.ns.Client.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: w.keys.Stream(q), Group: "workers", Start: "-", End: "+", Count: 3}).Result()
		for _, x := range ext {
			out = append(out, fmt.Sprintf("%s pending %s idle=%s deliveries=%d", q, x.ID, x.Idle.Round(time.Second), x.RetryCount))
		}
	}
	d, _ := w.e.ns.Client.ZCard(ctx, w.keys.Delayed()).Result()
	out = append(out, fmt.Sprintf("delayed=%d", d))
	return strings.Join(out, " ")
}
