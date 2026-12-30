package app_test

// G06.7G integrated proof of the recurring jobs, through the real composition root: one process,
// the real scheduler, outbox, Redis Streams and worker, real PostgreSQL and Redis, a manual clock,
// a stand-in SSO and controlled ESI and static data hosts. G06.7A to E each proved their own job in
// a world of its own; these tests put the four recurring jobs (retention, monitoring-sample,
// sde-sync, grants-rotate-keys) and the grants sync into ONE world and show each one's effect, a key
// change, owed purges that outlast a disabled import, a late sync that must not reach a reconsented
// grant, and sync success and failure. Synthetic data only.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

// keyB is a second 32-byte encryption key (base64), distinct from the default key of setup.
var keyB = base64.StdEncoding.EncodeToString([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef"))

// keyA is the default key of setup (see app_test.go).
const keyA = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// ctrlESI serves the assets of each character under the control of the test: an answer mode, a
// gate that holds the next request until released, and a count of the requests it saw.
type ctrlESI struct {
	srv *httptest.Server
	clk *clock.Manual

	mu     sync.Mutex
	assets map[uint64]string
	mode   string        // "ok", "503", "429", "403"
	gate   chan struct{} // set by holdNext, taken by the next request
	open   chan struct{} // the gate the held request waits on
	gated  int           // requests that arrived at the gate
	hits   int
}

func newCtrlESI(t *testing.T, clk *clock.Manual) *ctrlESI {
	t.Helper()
	f := &ctrlESI{clk: clk, assets: map[uint64]string{}, mode: "ok"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	t.Cleanup(f.release) // runs first: a held request must not block the server's close
	return f
}

func (f *ctrlESI) setMode(m string) { f.mu.Lock(); f.mode = m; f.mu.Unlock() }
func (f *ctrlESI) setAssets(c uint64, l string) {
	f.mu.Lock()
	f.assets[c] = l
	f.mu.Unlock()
}

// holdNext makes the next assets request wait until release is called; its answer is the list that
// is set at the moment the request arrives.
func (f *ctrlESI) holdNext() { f.mu.Lock(); f.gate = make(chan struct{}); f.mu.Unlock() }

// release lets every held request go on.
func (f *ctrlESI) release() {
	f.mu.Lock()
	g, o := f.gate, f.open
	f.gate, f.open = nil, nil
	f.mu.Unlock()
	if g != nil {
		close(g)
	}
	if o != nil {
		close(o)
	}
}

func (f *ctrlESI) held() int  { f.mu.Lock(); defer f.mu.Unlock(); return f.gated }
func (f *ctrlESI) total() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits }

var ctrlAssets = regexp.MustCompile(`^/characters/(\d+)/assets$`)

func (f *ctrlESI) handle(w http.ResponseWriter, r *http.Request) {
	m := ctrlAssets.FindStringSubmatch(r.URL.Path)
	if m == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var ch uint64
	fmt.Sscan(m[1], &ch)
	f.mu.Lock()
	f.hits++
	gate := f.gate
	var wait chan struct{}
	if gate != nil {
		f.gated++
		wait = gate
		f.open = gate
		f.gate = nil // only the next request is held
	}
	list, mode := f.assets[ch], f.mode
	f.mu.Unlock()
	if wait != nil {
		<-wait
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch mode {
	case "503":
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case "429":
		w.Header().Set("Retry-After", "1800")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	case "403":
		w.WriteHeader(http.StatusForbidden)
		return
	}
	now := time.UnixMilli(int64(f.clk.Now())).UTC()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Pages", "1")
	h.Set("Last-Modified", now.Format(http.TimeFormat))
	h.Set("Expires", now.Add(time.Minute).Format(http.TimeFormat))
	fmt.Fprint(w, list)
}

// jobsWorld is one installation that can be stopped and started again with another configuration,
// on the same database, Redis namespace, clock and controlled hosts.
type jobsWorld struct {
	iw   invWorld
	e    env
	clk  *clock.Manual
	esi  *ctrlESI
	sde  *fakeSDE
	sso  *ssotest.Server
	dc   *fakeDiscord
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	dist string

	cancel context.CancelFunc
}

func newJobsWorld(t *testing.T) *jobsWorld {
	t.Helper()
	restore := app.EnableCatalogRefresh()
	t.Cleanup(restore)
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
	clk := clock.NewManual(start0)
	w := &jobsWorld{e: e, clk: clk, esi: newCtrlESI(t, clk), sde: newFakeSDE(t), sso: ssotest.New(t, clk), dc: newFakeDiscord(t),
		pub: pub, priv: priv, dist: dist}
	w.iw.conn = pgtest.Connect(t, e.db)
	t.Cleanup(w.stop)
	return w
}

// start runs the process; kv overrides the configuration.
func (w *jobsWorld) start(t *testing.T, kv ...string) {
	t.Helper()
	base := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", w.dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(w.pub), "EVE__CLIENT_ID", w.sso.ClientID, "EVE__CLIENT_SECRET", w.sso.Secret}
	cfg := w.e.config(t, append(base, kv...)...)
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, w.e.logger(), app.Options{SSOBaseURL: w.sso.URL, DiscordBaseURL: w.dc.srv.URL,
		ESIBaseURL: w.esi.srv.URL, SDEBaseURL: w.sde.srv.URL, Clock: w.clk})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	w.cancel = cancel
	w.iw.world = world{r: r, sso: w.sso, dc: w.dc, priv: w.priv, log: w.e.log}
}

func (w *jobsWorld) stop() {
	if w.cancel == nil {
		return
	}
	w.cancel()
	_ = w.iw.world.r.Wait()
	w.cancel = nil
}

func (w *jobsWorld) seed(t *testing.T) {
	t.Helper()
	w.iw.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002) ON CONFLICT DO NOTHING`, jitaStation)
}

func (w *jobsWorld) ran(t *testing.T, jobType string) int {
	return w.iw.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = $1 AND status = 'succeeded'`, jobType)
}

// idle waits until no job is running and the outbox holds nothing unpublished.
func (w *jobsWorld) idle(t *testing.T, what string) {
	t.Helper()
	w.iw.waitFor(t, what, func() bool {
		return w.iw.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			w.iw.count(t, `SELECT COUNT(*) FROM outbox WHERE status <> 'published'`) == 0
	})
}

func TestTheFourRecurringJobsRunTogetherOnOneSchedulerAndEachHasItsEffect(t *testing.T) {
	w := newJobsWorld(t)
	w.start(t)
	w.seed(t)

	// Every one of the four is scheduled by the one process, with the contracted type, queue and interval.
	want := map[string]struct {
		jobType, queue string
		interval       int64
	}{
		"retention":          {"RunRetention", "jobs:maintenance", 600_000},
		"monitoring-sample":  {"SampleMonitoring", "jobs:maintenance", 60_000},
		"sde-sync":           {"SyncStaticData", "jobs:static-data", 86_400_000},
		"grants-rotate-keys": {"grants.rotate_keys", "jobs:maintenance", 3_600_000},
	}
	for key, x := range want {
		if n := w.iw.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = $1 AND job_type = $2 AND queue = $3 AND interval_ms = $4 AND enabled = 1`,
			key, x.jobType, x.queue, x.interval); n != 1 {
			t.Fatalf("schedule %s: %d rows match %+v", key, n, x)
		}
	}

	// A connected character with a sealed credential, imported through the real sync.
	a := w.iw.signIn(t, pilot(90000011, "Alpha"))
	w.esi.setAssets(90000011, assetsOfA())
	w.iw.grantAssets(t, a)
	w.iw.waitFor(t, "the first import", func() bool { return len(w.iw.stock(t, a).Snapshots) == 1 })

	// First round: each job ran once, by the scheduler, and left its effect.
	w.iw.waitFor(t, "the first run of all four", func() bool {
		for _, jt := range []string{"RunRetention", "SampleMonitoring", "SyncStaticData", "grants.rotate_keys"} {
			if w.ran(t, jt) < 1 {
				return false
			}
		}
		return true
	})
	if n := w.iw.count(t, `SELECT COUNT(*) FROM market_data_types`); n == 0 {
		t.Fatal("the catalog refresh ran but loaded no type")
	}
	if n := w.iw.count(t, `SELECT COALESCE(SUM(samples), 0)::int FROM monitoring_buckets`); n < 1 {
		t.Fatal("the sampler ran but stored no sample")
	}

	// Stop, change the key (the old one stays readable), put old finished work and a week-old
	// monitoring bucket in place, and start again: the next hour makes all four due at once.
	w.stop()
	// The clock moves between the two processes, as it does in life: a schedule's run is keyed by the
	// instant it was due, so a restart at the very same instant would repeat a key that already ran.
	w.clk.Advance(5 * time.Minute)
	old := int64(w.clk.Now()) - 20*retDay
	w.iw.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at, published_at)
VALUES ('old-ok', 'Evt', 'Maintenance', '{}', 'old-ok', 'published', 0, 1, $1)`, old)
	w.iw.sql(t, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at)
VALUES ('job-old-ok', 0, 'Echo', 'old-ok', 'c', 'succeeded', 1, 2)`)
	bucket := (int64(w.clk.Now()) - 9*retDay) / 900_000 * 900_000
	w.iw.sql(t, `INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms) VALUES ($1, 1, 0, $1, $1, 0)`, bucket)
	var keyBefore string
	if err := w.iw.conn.QueryRow(t.Context(), `SELECT key_id FROM grants_grants`).Scan(&keyBefore); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, jt := range []string{"RunRetention", "SampleMonitoring", "SyncStaticData", "grants.rotate_keys"} {
		counts[jt] = w.ran(t, jt)
	}
	w.sde.set(func() {
		w.sde.release = "R2"
		for k := range w.sde.versions {
			w.sde.versions[k] = "v2-" + k
		}
	})

	w.start(t, "SECURITY__ENCRYPTION_KEY", keyB, "SECURITY__ENCRYPTION_KEY_PREVIOUS", keyA)
	w.clk.Advance(25 * time.Hour)
	var lagging []string
	w.iw.waitFor(t, "a second run of all four after a day, still waiting for: "+strings.Join(lagging, ","), func() bool {
		lagging = lagging[:0]
		for jt, n := range counts {
			if w.ran(t, jt) <= n {
				lagging = append(lagging, jt)
			}
		}
		return len(lagging) == 0
	})
	w.idle(t, "the second round to finish")

	if n := w.iw.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_id = 'job-old-ok'`); n != 0 {
		t.Fatalf("retention left the old finished execution (%d)", n)
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM outbox WHERE event_id = 'old-ok'`); n != 0 {
		t.Fatalf("retention left the old outbox row (%d)", n)
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM monitoring_buckets WHERE bucket_start = $1`, bucket); n != 0 {
		t.Fatalf("retention left the week-old monitoring bucket (%d)", n)
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM monitoring_buckets WHERE bucket_start >= $1`, int64(w.clk.Now())/900_000*900_000-900_000); n < 1 {
		t.Fatal("retention removed the current monitoring data")
	}
	if got := w.iw.count(t, `SELECT COUNT(*) FROM market_data_sde_release WHERE release_id = 'R2'`); got != 1 {
		t.Fatalf("the catalog is not at the second release")
	}
	var keyAfter string
	if err := w.iw.conn.QueryRow(t.Context(), `SELECT key_id FROM grants_grants`).Scan(&keyAfter); err != nil {
		t.Fatal(err)
	}
	if keyAfter == keyBefore {
		t.Fatalf("the credential was not re-sealed under the new key (still %q)", keyAfter)
	}

	// A day has passed, so the browser session is gone: the same pilot signs in again.
	a = w.iw.signIn(t, pilot(90000011, "Alpha"))

	// The re-sealed credential still opens: the next import refreshes the token with it and reads ESI.
	hits := w.esi.total()
	w.esi.setAssets(90000011, assetsOfB())
	w.clk.Advance(67 * time.Minute)
	w.iw.waitFor(t, "an import with the re-sealed credential", func() bool { return w.esi.total() > hits })
	w.iw.waitFor(t, "the stock to follow the new answer", func() bool {
		l, ok := w.iw.stock(t, a).line("character", tritaniumType)
		return ok && l.Eligible == 42
	})
	if n := w.iw.count(t, `SELECT COUNT(*) FROM grants_grants WHERE status = 'active'`); n != 1 {
		t.Fatalf("the grant is not active after the rotation: %d", n)
	}
}

func TestOwedPurgesAreRetriedByTheScheduleEvenWhenTheImportIsSwitchedOff(t *testing.T) {
	w := newJobsWorld(t)
	w.start(t)
	w.seed(t)
	a := w.iw.signIn(t, pilot(90000021, "Alpha"))
	w.esi.setAssets(90000021, assetsOfA())
	w.iw.grantAssets(t, a)
	w.iw.waitFor(t, "the import", func() bool { return len(w.iw.stock(t, a).Snapshots) == 1 })

	// The data cannot be deleted for a while: the purge after the disconnect fails.
	w.iw.sql(t, `CREATE FUNCTION g067g_block() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'purge blocked'; END $$`)
	w.iw.sql(t, `CREATE TRIGGER g067g_block BEFORE DELETE ON inventory_snapshots FOR EACH ROW EXECUTE FUNCTION g067g_block()`)
	var grantID string
	if err := w.iw.conn.QueryRow(t.Context(), `SELECT grant_id FROM grants_grants`).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	status, raw := w.iw.send(t, "DELETE", "/api/v1/grants/"+grantID, "", a)
	t.Logf("disconnect: %d %s", status, raw)
	if n := w.iw.count(t, `SELECT COUNT(*) FROM grants_pending_purges`); n != 1 {
		t.Fatalf("the failed purge is not owed (%d rows); disconnect answered %d", n, status)
	}

	// Restart with the import switched off: the start cannot finish the purge either and keeps it owed.
	w.stop()
	w.start(t, "INVENTORY__ENABLED", "false")
	if n := w.iw.count(t, `SELECT COUNT(*) FROM grants_pending_purges`); n != 1 {
		t.Fatalf("the owed purge vanished while it still fails: %d", n)
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'grants-rotate-keys' AND enabled = 1`); n != 1 {
		t.Fatalf("no schedule keeps retrying the owed purge: %d", n)
	}

	// The obstacle goes. Nothing but the hourly schedule is left to finish the purge.
	runs := w.ran(t, "grants.rotate_keys")
	w.iw.sql(t, `DROP TRIGGER g067g_block ON inventory_snapshots`)
	w.clk.Advance(67 * time.Minute)
	w.iw.waitFor(t, "the scheduled sweep to clear the owed purge", func() bool {
		return w.ran(t, "grants.rotate_keys") > runs && w.iw.count(t, `SELECT COUNT(*) FROM grants_pending_purges`) == 0
	})
	if n := w.iw.count(t, `SELECT COUNT(*) FROM inventory_snapshots`); n != 0 {
		t.Fatalf("the swept purge left %d snapshots of the removed character", n)
	}
}

func TestALateSyncCannotWriteIntoAGrantThatWasReconsentedMeanwhile(t *testing.T) {
	w := newJobsWorld(t)
	w.start(t)
	w.seed(t)
	a := w.iw.signIn(t, pilot(90000031, "Alpha"))

	// The first import reaches ESI and waits there, holding the OLD list.
	w.esi.setAssets(90000031, assetsOfB()) // 42 Tritanium: the stale answer
	w.esi.holdNext()
	w.iw.grantAssets(t, a)
	w.iw.waitFor(t, "the first sync to reach ESI", func() bool { return w.esi.held() == 1 })

	// The player disconnects and connects again; the new grant's own import sees the NEW list.
	var oldGrant string
	if err := w.iw.conn.QueryRow(t.Context(), `SELECT grant_id FROM grants_grants`).Scan(&oldGrant); err != nil {
		t.Fatal(err)
	}
	if status, raw := w.iw.send(t, "DELETE", "/api/v1/grants/"+oldGrant, "", a); status != 204 {
		t.Fatalf("disconnect: %d %s", status, raw)
	}
	w.esi.setAssets(90000031, assetsOfA()) // 5,000 Tritanium
	w.iw.grantAssets(t, a)
	w.iw.waitFor(t, "the new grant's import", func() bool {
		l, ok := w.iw.stock(t, a).line("character", tritaniumType)
		return ok && l.Eligible == 5000
	})

	// Now the old request is answered. Whatever the old job does, the new grant keeps its own data.
	w.esi.release()
	w.iw.waitFor(t, "every sync job to end", func() bool {
		return w.iw.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'grants.sync' AND status IN ('running','retry')`) == 0
	})
	l, ok := w.iw.stock(t, a).line("character", tritaniumType)
	if !ok || l.Eligible != 5000 {
		t.Fatalf("the late sync of the replaced grant changed the new grant's stock: %+v %v", l, ok)
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM grants_sync_state WHERE grant_id = $1`, oldGrant); n != 0 {
		t.Fatalf("the replaced grant has a sync state again")
	}
	if n := w.iw.count(t, `SELECT COUNT(*) FROM inventory_snapshots WHERE is_current = 1`); n != 1 {
		t.Fatalf("%d current snapshots, want exactly the new grant's", n)
	}
}

func TestASealedGrantSyncSucceedsFailsAndRecoversWithControlledUpstreams(t *testing.T) {
	w := newJobsWorld(t)
	w.start(t)
	w.seed(t)
	a := w.iw.signIn(t, pilot(90000041, "Alpha"))
	w.esi.setAssets(90000041, assetsOfA())
	w.iw.grantAssets(t, a)
	w.iw.waitFor(t, "the first import", func() bool { return len(w.iw.stock(t, a).Snapshots) == 1 })
	state := func() (string, int) {
		var s string
		var f int
		if err := w.iw.conn.QueryRow(t.Context(), `SELECT error_state, failures FROM grants_sync_state WHERE source = 'assets'`).Scan(&s, &f); err != nil {
			t.Fatal(err)
		}
		return s, f
	}
	if s, f := state(); s != "ok" || f != 0 {
		t.Fatalf("after a success: %s %d", s, f)
	}

	// ESI is down: the source turns stale, counts the failure and the stock stays as it was.
	w.esi.setMode("503")
	before := w.esi.total()
	w.clk.Advance(67 * time.Minute)
	w.iw.waitFor(t, "a failing sync", func() bool { s, f := state(); return s == "stale" && f >= 1 && w.esi.total() > before })
	if l, ok := w.iw.stock(t, a).line("character", tritaniumType); !ok || l.Eligible != 5000 {
		t.Fatalf("an outage changed the stock: %+v %v", l, ok)
	}

	// ESI is back: the source recovers on its own.
	w.esi.setMode("ok")
	w.esi.setAssets(90000041, assetsOfB())
	w.clk.Advance(2 * time.Hour)
	w.iw.waitFor(t, "recovery", func() bool {
		s, f := state()
		l, ok := w.iw.stock(t, a).line("character", tritaniumType)
		return s == "ok" && f == 0 && ok && l.Eligible == 42
	})

	// ESI refuses the token: the grant needs reauthorisation and its schedules stop.
	w.esi.setMode("403")
	w.clk.Advance(2 * time.Hour)
	w.iw.waitFor(t, "the grant to need reauthorisation", func() bool {
		return w.iw.count(t, `SELECT COUNT(*) FROM grants_grants WHERE status = 'needs_reauth'`) == 1
	})
	if n := w.iw.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE starts_with(schedule_key, 'grants-sync:') AND enabled = 1`); n != 0 {
		t.Fatalf("%d sync schedules stayed enabled for a grant that needs reauthorisation", n)
	}
}
