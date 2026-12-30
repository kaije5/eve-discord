package app_test

// End-to-end tests of the catalog refresh (G06.7D): the sde-sync schedule, the SyncStaticData job
// through the real scheduler, outbox, Redis streams and workers, and the catalog tables of
// PostgreSQL. The static data export is a controlled server serving small synthetic tables (the
// reference's own fixtures); nothing reaches the real host. The clock is manual.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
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
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

var sdeTables = []string{"types", "groups", "mapRegions", "mapSolarSystems", "npcStations", "npcCorporations", "stationOperations"}

// fakeSDE is a static data export host. Its release can be replaced between runs; it counts the
// requests for the index and for each table.
type fakeSDE struct {
	srv *httptest.Server

	mu       sync.Mutex
	release  string
	versions map[string]string
	bodies   map[string][]byte // plain JSON lines by table
	down     bool              // answers 503
	indexReq int
	tableReq map[string]int
}

func gzipped(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	return out.Bytes()
}

func newFakeSDE(t *testing.T) *fakeSDE {
	t.Helper()
	f := &fakeSDE{release: "R1", versions: map[string]string{}, bodies: map[string][]byte{}, tableReq: map[string]int{}}
	for _, name := range sdeTables {
		b, err := os.ReadFile(filepath.Join(cases.Root(t), "..", "crates", "platform-eve", "tests", "fixtures", "sde", name+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		f.bodies[name] = b
		f.versions[name] = "v1-" + name
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSDE) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.URL.Path == "/tranquility/latest/":
		http.Redirect(w, r, "/tranquility/"+f.release+"/index", http.StatusFound)
	case strings.HasSuffix(r.URL.Path, "/index"):
		f.indexReq++
		tables := map[string]any{}
		for _, name := range sdeTables {
			tables[name] = map[string]any{"version": f.versions[name], "jsonl": map[string]string{"url": f.srv.URL + "/tranquility/" + f.release + "/" + name + ".jsonl"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"release": f.release, "buildNumber": 1, "tables": tables})
	case strings.HasSuffix(r.URL.Path, ".jsonl"):
		name := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".jsonl")
		body, ok := f.bodies[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.tableReq[name]++
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gzipped(body))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSDE) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeSDE) tableDownloads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.tableReq {
		n += c
	}
	return n
}

type sdeWorld struct {
	e    env
	clk  *clock.Manual
	sde  *fakeSDE
	conn *pgx.Conn
	cfg  *config.Config
	r    *app.Running
	stop context.CancelFunc
}

func newSDEWorld(t *testing.T, kv ...string) *sdeWorld {
	t.Helper()
	restore := app.EnableCatalogRefresh()
	t.Cleanup(restore)
	e := setup(t)
	w := &sdeWorld{e: e, clk: clock.NewManual(start0), sde: newFakeSDE(t), conn: pgtest.Connect(t, e.db)}
	w.cfg = e.config(t, append([]string{"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50"}, kv...)...)
	t.Cleanup(func() { w.stopApp() })
	return w
}

func (w *sdeWorld) startApp(t *testing.T, base string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, w.cfg, w.e.logger(), app.Options{Clock: w.clk, SDEBaseURL: base})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	w.r, w.stop = r, cancel
}

func (w *sdeWorld) stopApp() {
	if w.stop == nil {
		return
	}
	w.stop()
	_ = w.r.Wait()
	w.stop = nil
}

func (w *sdeWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *sdeWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *sdeWorld) release(t *testing.T) string {
	t.Helper()
	var s string
	err := w.conn.QueryRow(context.Background(), `SELECT release_id FROM market_data_sde_release`).Scan(&s)
	if err == pgx.ErrNoRows {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (w *sdeWorld) waitFor(t *testing.T, what string, cond func() bool) {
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

// runs counts the executions of the refresh with the given status.
func (w *sdeWorld) runs(t *testing.T, status string) int {
	return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'SyncStaticData' AND status = $1`, status)
}

func (w *sdeWorld) typeNames(t *testing.T) string {
	t.Helper()
	rows, err := w.conn.Query(context.Background(), `SELECT name FROM market_data_types ORDER BY type_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	return strings.Join(names, ",")
}

// stored is how the job tables spell a category (as the Rust deployment wrote it).
func stored(c fault.Category) string {
	var b strings.Builder
	for _, part := range strings.Split(c.String(), "_") {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

func TestAFirstStartLoadsTheCatalogAndTheScheduleKeepsItFresh(t *testing.T) {
	w := newSDEWorld(t)
	w.startApp(t, w.sde.srv.URL)
	// The schedule exists at the start and is due at once: a first start loads the catalog without
	// waiting a day.
	w.waitFor(t, "the first import", func() bool { return w.release(t) == "R1" })
	w.waitFor(t, "the job to succeed", func() bool { return w.runs(t, "succeeded") == 1 })
	// Published types only, by id: 25 Corpse Male, 34 Tritanium, 35 Pyerite (type 0 is unpublished).
	if got := w.typeNames(t); got != "Corpse Male,Tritanium,Pyerite" {
		t.Fatalf("types %q", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_types WHERE marketable = 1`); n != 2 {
		t.Fatalf("marketable types %d", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_regions`); n != 2 {
		t.Fatalf("regions %d", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_stations WHERE station_id = 60003760 AND name = 'Jita - Caldari Navy Assembly Plant' AND region_id = 10000002`); n != 1 {
		t.Fatalf("jita %d", n)
	}
	// The next run is one interval ahead (the scheduler spreads the first run by up to a tenth).
	var next, interval int64
	if err := w.conn.QueryRow(context.Background(), `SELECT next_run_at, interval_ms FROM scheduled_jobs WHERE schedule_key = 'sde-sync'`).Scan(&next, &interval); err != nil {
		t.Fatal(err)
	}
	lo, hi := int64(start0)+interval, int64(start0)+interval+interval/10
	if interval != 86_400_000 || next < lo || next > hi {
		t.Fatalf("next run %d, want within [%d, %d] (interval %d)", next, lo, hi, interval)
	}
	downloads := w.sde.tableDownloads()
	if downloads != len(sdeTables) {
		t.Fatalf("%d table downloads for the first import", downloads)
	}

	// A day later the schedule fires again and finds the same fingerprint: one small request, no
	// table is downloaded, the catalog is untouched.
	w.clk.Advance(27 * time.Hour) // past the interval plus the scheduler's tenth of spread
	w.waitFor(t, "the second run", func() bool { return w.runs(t, "succeeded") == 2 })
	if got := w.sde.tableDownloads(); got != downloads {
		t.Fatalf("an unchanged release was downloaded again (%d tables)", got)
	}
}

func TestARestartMakesTheRefreshDueAtOnceAndAnUnchangedReleaseCostsNoDownload(t *testing.T) {
	w := newSDEWorld(t)
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the first import", func() bool { return w.release(t) == "R1" && w.runs(t, "succeeded") == 1 })
	w.stopApp()
	downloads := w.sde.tableDownloads()
	w.clk.Advance(time.Minute) // a scheduled run is keyed by the instant it was due: a new start is a new instant
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the run after the restart", func() bool { return w.runs(t, "succeeded") == 2 })
	if got := w.sde.tableDownloads(); got != downloads {
		t.Fatalf("a restart downloaded %d more tables", got-downloads)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_types`); n != 3 {
		t.Fatalf("types %d", n)
	}
}

// A release that cannot be read in full never replaces the catalog: not a bad row, not a missing
// table, not a host that is down; the job fails with the category the retry policy reads, and a
// later good release replaces the old catalog whole.
func TestAFailingReleaseKeepsTheGoodCatalogAndALaterGoodOneReplacesItWhole(t *testing.T) {
	w := newSDEWorld(t)
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the first import", func() bool { return w.release(t) == "R1" && w.runs(t, "succeeded") == 1 })
	before := w.typeNames(t)
	w.stopApp()

	// R2: a new table version whose regions table has a bad row at line 2.
	w.clk.Advance(time.Minute)
	w.sde.set(func() {
		w.sde.release = "R2"
		w.sde.versions["mapRegions"] = "v2-mapRegions"
		w.sde.bodies["mapRegions"] = []byte("{\"regionID\":1,\"name\":{\"en\":\"A\"}}\nnot json\n")
	})
	w.startApp(t, w.sde.srv.URL)
	// Malformed data is permanent: the attempt is dead-lettered, and the next scheduled run looks again.
	w.waitFor(t, "the bad release to be dead-lettered", func() bool { return w.runs(t, "dead_lettered") >= 1 })
	if got := w.release(t); got != "R1" {
		t.Fatalf("a bad release replaced the catalog: %q", got)
	}
	if got := w.typeNames(t); got != before || w.count(t, `SELECT COUNT(*) FROM market_data_regions`) != 2 {
		t.Fatalf("catalog changed: %q", got)
	}
	var category, msg string
	if err := w.conn.QueryRow(context.Background(), `SELECT error_category, error_message FROM job_executions WHERE job_type = 'SyncStaticData' AND status = 'dead_lettered' ORDER BY started_at DESC LIMIT 1`).Scan(&category, &msg); err != nil {
		t.Fatal(err)
	}
	if category != stored(fault.UpstreamProtocol) || !strings.Contains(msg, "table mapRegions has an invalid row at line 2") {
		t.Fatalf("category %q message %q", category, msg)
	}
	w.stopApp()

	// The export is down: the failure is transient, the catalog stays.
	w.clk.Advance(time.Minute)
	w.sde.set(func() { w.sde.down = true })
	retries := w.runs(t, "retry")
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the outage to put the job up for retry", func() bool { return w.runs(t, "retry") > retries })
	if err := w.conn.QueryRow(context.Background(), `SELECT error_category FROM job_executions WHERE job_type = 'SyncStaticData' AND status = 'retry' ORDER BY started_at DESC LIMIT 1`).Scan(&category); err != nil || category != stored(fault.TransientInfra) {
		t.Fatalf("category %q %v", category, err)
	}
	w.stopApp()

	// R2 repaired and larger: it replaces the old catalog whole.
	w.clk.Advance(time.Minute)
	w.sde.set(func() {
		w.sde.down = false
		w.sde.bodies["mapRegions"] = []byte(`{"regionID":10000002,"name":{"en":"The Forge"}}` + "\n")
		w.sde.bodies["types"] = []byte(`{"typeID":40,"groupID":18,"name":{"en":"Megacyte"},"published":true,"marketGroupID":1857}` + "\n")
		w.sde.versions["types"] = "v2-types"
	})
	succeeded := w.runs(t, "succeeded")
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the repaired release", func() bool { return w.release(t) == "R2" && w.runs(t, "succeeded") > succeeded })
	if got := w.typeNames(t); got != "Megacyte" {
		t.Fatalf("types %q", got)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_regions`); n != 1 {
		t.Fatalf("regions %d", n)
	}
}

func TestAnUnreachableExportAtTheFirstLoadLeavesTheCatalogEmptyAndTheAppServing(t *testing.T) {
	w := newSDEWorld(t)
	w.startApp(t, "http://127.0.0.1:1")
	w.waitFor(t, "the first load to fail", func() bool { return w.runs(t, "retry") >= 1 })
	if w.release(t) != "" || w.count(t, `SELECT COUNT(*) FROM market_data_types`) != 0 {
		t.Fatal("something was stored from an unreachable export")
	}
	if code, _ := get(t, w.r, "/healthz"); code != 200 {
		t.Fatalf("healthz %d", code)
	}
	// A transient failure is retried by the job system, not given up: the row waits for its retry.
	if n := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'SyncStaticData' AND status = 'retry' AND error_category = $1 AND retry_at IS NOT NULL`, stored(fault.TransientInfra)); n < 1 {
		t.Fatalf("no retry was scheduled (%d)", n)
	}
}

func TestTheRefreshIntervalFollowsConfigurationAtEveryStart(t *testing.T) {
	w := newSDEWorld(t, "MARKET__SDE_SYNC_INTERVAL_SECS", "3600")
	w.startApp(t, w.sde.srv.URL)
	w.waitFor(t, "the first import", func() bool { return w.release(t) == "R1" })
	var interval int64
	if err := w.conn.QueryRow(context.Background(), `SELECT interval_ms FROM scheduled_jobs WHERE schedule_key = 'sde-sync'`).Scan(&interval); err != nil || interval != 3_600_000 {
		t.Fatalf("interval %d %v", interval, err)
	}
}
