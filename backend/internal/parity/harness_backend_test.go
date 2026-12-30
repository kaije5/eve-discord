package parity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/compare"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

const (
	envPrefix = "EVE_COMPANION__"
	// publicOrigin is the configured public origin of both backends. Sign-in redirects point at
	// it; the harness rewrites them to the backend's real listening address.
	publicOrigin = "http://localhost:8080"
)

// Kind names a backend under comparison.
type Kind string

const (
	Go   Kind = "go"
	Rust Kind = "rust"
)

// Backend is one backend under comparison, with a database, a Redis namespace, a stand-in SSO and
// a recording Discord of its own. It implements compare.Target, compare.Starter and
// compare.Observer.
type Backend struct {
	kind    Kind
	tb      testing.TB
	rules   *Rules
	rustBin string // path of the built Rust parity server (Rust only)

	db   pgtest.Database
	ns   redistest.Namespace
	conn *pgx.Conn
	sso  *ssotest.Server
	dc   *discordRecorder
	sde  *sdeHost

	base    string // http://host:port of the application
	control string // Rust control interface
	stop    func()
	logs    *lockedBuffer

	sessions map[string]*session
	env      *compare.Env
	start    int64 // the scenario's first instant, Unix ms
	client   *http.Client
	// sampledAt is the clock instant of the last monitoring sample the harness took, 0 before any.
	sampledAt int64
}

type session struct {
	cookie *http.Cookie
	csrf   string
}

// NewBackend prepares a backend of the given kind. rustBin is the path of the Rust parity server
// binary (see scripts/parity-rust.sh) and is only used for Rust.
func NewBackend(tb testing.TB, kind Kind, rules *Rules, rustBin string) *Backend {
	b := &Backend{kind: kind, tb: tb, rules: rules, rustBin: rustBin, sessions: map[string]*session{},
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 30 * time.Second}}
	rules.opener = b.openSealed
	return b
}

// Conn is the backend's own database connection, for tests that look at durable state.
func (b *Backend) Conn() *pgx.Conn { return b.conn }

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

// Start creates the database from the shared migration history, loads the synthetic snapshot,
// starts the stand-ins and the application.
func (b *Backend) Start(ctx context.Context, env *compare.Env, sc compare.Scenario) error {
	b.env = env
	b.start = sc.Seed.ClockUnixMs
	b.db = pgtest.Migrated(b.tb)
	b.ns = redistest.New(b.tb)
	var err error
	b.conn, err = pgx.Connect(ctx, b.db.URL)
	if err != nil {
		return err
	}
	b.tb.Cleanup(func() { _ = b.conn.Close(context.Background()) })
	snapshot, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "parity", "snapshot.sql"))
	if err != nil {
		return err
	}
	for _, name := range sc.Seed.Fragments {
		if name != filepath.Base(name) {
			return fmt.Errorf("fragment %q must be a file name", name)
		}
		frag, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "parity", "fragments", name))
		if err != nil {
			return err
		}
		snapshot = append(append(snapshot, '\n'), frag...)
	}
	if _, err := b.conn.Exec(ctx, string(snapshot)); err != nil {
		return fmt.Errorf("the synthetic snapshot did not load: %w", err)
	}
	// The monitoring sample is held: both backends keep an existing schedule's enabled flag, so a row
	// that starts disabled never runs by itself. A sample that fires at the instant of a collection,
	// an evaluation or a delivery sees a different half of that work in each run, in either backend,
	// so the harness takes it at rest instead (sampleAtRest).
	if _, err := b.conn.Exec(ctx, `INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ('monitoring-sample', 'jobs:maintenance', 'SampleMonitoring', 1, '{}', 60000, $1, 0, $1)`, b.start); err != nil {
		return fmt.Errorf("the held monitoring schedule: %w", err)
	}
	b.sso = ssotest.New(b.tb, env.Clock)
	b.dc = newDiscordRecorder(b.tb)
	b.sde = newSDEHost(b.tb, sc.Seed.SDE)

	dist := filepath.Join(b.tb.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		return err
	}
	addr := "127.0.0.1:0"
	if b.kind == Rust {
		if addr, err = freeAddr(); err != nil {
			return err
		}
	}
	pairs := map[string]string{
		"APP__ENVIRONMENT": "test", "APP__BIND_ADDR": addr, "APP__PUBLIC_BASE_URL": publicOrigin,
		"APP__SHUTDOWN_TIMEOUT_SECS": "2",
		"DISCORD__APPLICATION_ID":    "111", "DISCORD__BOT_TOKEN": "parity-bot-token",
		"EVE__CLIENT_ID": b.sso.ClientID, "EVE__CLIENT_SECRET": b.sso.Secret,
		"EVE__REDIRECT_URI": publicOrigin + "/auth/callback", "EVE__ESI_BASE_URL": env.ESI.URL(),
		"DATABASE__URL": b.db.URL,
		"REDIS__URL":    b.ns.URL, "REDIS__KEY_NAMESPACE": b.ns.Prefix,
		"SECURITY__ENCRYPTION_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"WEB__ENABLED":             "true", "WEB__ASSETS_DIR": dist, "WEB__SESSION_TTL_SECS": "604800",
		"WORKERS__SCHEDULER_INTERVAL_SECS": "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS": "50",
	}
	for k, v := range defaultFlags {
		pairs[k] = v
	}
	for k, v := range sc.Seed.Config {
		pairs[k] = v
	}
	switch b.kind {
	case Go:
		return b.startGo(ctx, env, pairs)
	case Rust:
		return b.startRust(ctx, env, sc, pairs)
	}
	return fmt.Errorf("unknown backend %q", b.kind)
}

// defaultFlags switches every module on, as the deployment does.
var defaultFlags = map[string]string{
	"GRANTS__ENABLED": "true", "INVENTORY__ENABLED": "true", "INVENTORY__RESERVATIONS_ENABLED": "true",
	"CONTRACTS__ENABLED": "true", "CONTRACTS__IMPORTS_ENABLED": "true", "CONTRACTS__REMINDERS_ENABLED": "true",
	"LOGISTICS__ENABLED": "true", "LOGISTICS__DISPATCH_ENABLED": "true",
	"INDUSTRY__ENABLED": "true", "INDUSTRY__PLANS_ENABLED": "true",
	"COLONIES__ENABLED": "true", "COLONIES__REMINDERS_ENABLED": "true",
	"FINANCE__ENABLED": "true", "FINANCE__IMPORTS_ENABLED": "true",
	"PLANNING__ENABLED": "true", "PLANNING__SUGGESTIONS_ENABLED": "true",
}

func (b *Backend) startGo(ctx context.Context, env *compare.Env, pairs map[string]string) error {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pairs["DISCORD__PUBLIC_KEY"] = hex.EncodeToString(pub)
	pairs["DATABASE__MIGRATIONS_DIR"] = filepath.Join(repoRoot(), "migrations", "postgres")
	var kv []config.Pair
	for k, v := range pairs {
		kv = append(kv, config.Pair{Key: envPrefix + k, Value: v})
	}
	cfg, err := config.FromPairs(kv)
	if err != nil {
		return err
	}
	b.logs = &lockedBuffer{}
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	r, err := app.StartWith(run, cfg, slog.New(slog.NewJSONHandler(b.logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		app.Options{Clock: env.Clock, SDEBaseURL: b.sde.srv.URL, SSOBaseURL: b.sso.URL, DiscordBaseURL: b.dc.srv.URL, ESIBaseURL: env.ESI.URL(),
			// The Rust reference always lists a gateway, which no harness shard ever reports. Go has no gateway, so the sample lists one that never reports either.
			MonitoringGateway: func() *bool { return nil }})
	if err != nil {
		stop()
		return fmt.Errorf("go backend: %w", err)
	}
	b.base = "http://" + r.Addr().String()
	b.stop = func() { stop(); _ = r.Wait() }
	return nil
}

func (b *Backend) startRust(ctx context.Context, env *compare.Env, sc compare.Scenario, pairs map[string]string) error {
	if b.rustBin == "" {
		return fmt.Errorf("no Rust parity server: build it with scripts/parity-rust.sh and set PARITY_RUST_SERVER")
	}
	control, err := freeAddr()
	if err != nil {
		return err
	}
	cmd := exec.Command(b.rustBin, "--ignored", "--exact", "--nocapture", "serve_the_reference_for_the_parity_runner")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "PARITY_CONTROL_ADDR=" + control,
		fmt.Sprintf("PARITY_CLOCK_MS=%d", sc.Seed.ClockUnixMs), "PARITY_SSO_BASE_URL=" + b.sso.URL, "PARITY_SDE_BASE_URL=" + b.sde.srv.URL, "RUST_BACKTRACE=1"}
	for k, v := range pairs {
		cmd.Env = append(cmd.Env, envPrefix+k+"="+v)
	}
	b.logs = &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = b.logs, b.logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	b.stop = func() {
		_, _ = b.client.Post("http://"+control+"/stop", "text/plain", nil)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}
	b.control = "http://" + control
	b.base = "http://" + pairs["APP__BIND_ADDR"]
	// Ready: the readiness probe answers 200.
	deadline := time.Now().Add(60 * time.Second)
	for {
		select {
		case <-done:
			return fmt.Errorf("the Rust reference stopped while starting:\n%s", tail(b.logs.String()))
		default:
		}
		if resp, err := b.client.Get(b.base + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		if time.Now().After(deadline) {
			b.stop()
			return fmt.Errorf("the Rust reference did not become ready:\n%s", tail(b.logs.String()))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func tail(s string) string {
	if len(s) > 2400 {
		return s[:1200] + "\n...\n" + s[len(s)-1200:]
	}
	return s
}

// Stop stops the application.
func (b *Backend) Stop(context.Context) error {
	if b.stop != nil {
		b.stop()
	}
	if dir := os.Getenv("PARITY_DUMP"); dir != "" && b.logs != nil {
		_ = os.WriteFile(filepath.Join(dir, strings.ReplaceAll(b.tb.Name(), "/", "_")+"."+string(b.kind)+".log"), []byte(b.logs.String()), 0o644)
	}
	return nil
}

// Logs is what the application wrote, for a failing run.
func (b *Backend) Logs() string {
	if b.logs == nil {
		return ""
	}
	return b.logs.String()
}

// syncClock moves a Rust backend's manual clock to the environment's.
func (b *Backend) syncClock() error {
	if b.kind != Rust {
		return nil
	}
	resp, err := b.client.Post(fmt.Sprintf("%s/clock?ms=%d", b.control, int64(b.env.Clock.Now())), "text/plain", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("clock: %d", resp.StatusCode)
	}
	return nil
}

func (b *Backend) rewrite(location string) (string, error) {
	u, err := url.Parse(location)
	if err != nil {
		return "", err
	}
	return b.base + u.RequestURI(), nil
}

// signIn runs the whole browser sign-in of the workspace's first character against the real
// endpoints and the stand-in SSO.
func (b *Backend) signIn(alias string) (*session, error) {
	chars := b.env.Characters[alias]
	if len(chars) == 0 {
		return nil, nil
	}
	start, err := b.client.Get(b.base + "/api/v1/session/login")
	if err != nil {
		return nil, err
	}
	start.Body.Close()
	binding := cookieNamed(start, "eve_login")
	if start.StatusCode != 303 || binding == nil {
		return nil, fmt.Errorf("sign-in start: %d, login cookie %v", start.StatusCode, binding)
	}
	b.sso.NextLogin(ssotest.Claims{Character: chars[0], Name: alias, Owner: "owner-" + alias})
	authorize, err := b.client.Get(start.Header.Get("Location"))
	if err != nil {
		return nil, err
	}
	authorize.Body.Close()
	back, err := b.rewrite(authorize.Header.Get("Location"))
	if err != nil {
		return nil, err
	}
	req, _ := http.NewRequest("GET", back, nil)
	req.AddCookie(binding)
	done, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	done.Body.Close()
	cookie := cookieNamed(done, "eve_session")
	if done.StatusCode != 303 || cookie == nil {
		return nil, fmt.Errorf("sign-in callback: %d, session cookie %v", done.StatusCode, cookie)
	}
	s := &session{cookie: cookie}
	resp, err := b.send(s, "GET", "/api/v1/me", nil)
	if err != nil {
		return nil, err
	}
	var me struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(resp.Body, &me); err != nil || me.CSRF == "" {
		return nil, fmt.Errorf("me after sign-in: %d %s", resp.Status, resp.Body)
	}
	s.csrf = me.CSRF
	return s, nil
}

// consentMethod is the scenario's pseudo-method for the whole browser consent: start it with a POST
// to the path, let the stand-in SSO approve it for the character's recorded owner with exactly the
// scopes the authorise URL asks for, and come back through the shared callback with the session. The
// answer is the callback's status and where it sent the browser. Each backend seals the refresh
// token it gets with its own vault, so what is stored differs in form and is compared by its
// plaintext (see sealedColumns in the rules).
const consentMethod = "CONSENT"

func (b *Backend) consent(s *session, path string, body []byte) (compare.Response, error) {
	start, err := b.send(s, "POST", path, body)
	if err != nil || start.Status != 200 {
		return start, err
	}
	var started struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := json.Unmarshal(start.Body, &started); err != nil || started.AuthorizeURL == "" {
		return start, fmt.Errorf("consent start: %s", start.Body)
	}
	var want struct {
		Character string `json:"character_id"`
	}
	if err := json.Unmarshal(body, &want); err != nil {
		return start, err
	}
	var character uint64
	if _, err := fmt.Sscan(want.Character, &character); err != nil {
		return start, err
	}
	var owner string
	if err := b.conn.QueryRow(context.Background(), `SELECT owner_hash FROM accounts_characters WHERE character_id = $1`, int64(character)).Scan(&owner); err != nil {
		return start, fmt.Errorf("the consenting character is not seeded: %w", err)
	}
	b.sso.NextLogin(ssotest.Claims{Character: character, Name: "Pilot", Owner: owner})
	approve, err := b.client.Get(started.AuthorizeURL)
	if err != nil {
		return start, err
	}
	approve.Body.Close()
	back, err := b.rewrite(approve.Header.Get("Location"))
	if err != nil {
		return start, err
	}
	req, _ := http.NewRequest("GET", back, nil)
	req.AddCookie(s.cookie)
	done, err := b.client.Do(req)
	if err != nil {
		return start, err
	}
	done.Body.Close()
	loc, _ := json.Marshal(map[string]string{"location": strings.TrimPrefix(done.Header.Get("Location"), b.base)})
	return compare.Response{Status: done.StatusCode, Body: loc}, nil
}

func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name && c.MaxAge >= 0 && c.Value != "" {
			return c
		}
	}
	return nil
}

func (b *Backend) send(s *session, method, path string, body []byte) (compare.Response, error) {
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, b.base+path, rd)
	if err != nil {
		return compare.Response{}, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if s != nil {
		req.AddCookie(s.cookie)
		if method != "GET" && method != "HEAD" {
			req.Header.Set("Origin", publicOrigin)
			if s.csrf != "" {
				req.Header.Set("X-CSRF-Token", s.csrf)
			}
		}
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return compare.Response{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return compare.Response{}, err
	}
	out := compare.Response{Status: resp.StatusCode}
	if len(bytes.TrimSpace(raw)) > 0 {
		out.Body = raw
	}
	return out, nil
}

// Do sends one request as the workspace's signed-in pilot. A workspace with no characters sends
// it anonymously.
func (b *Backend) Do(_ context.Context, env *compare.Env, req compare.Request) (compare.Response, error) {
	if err := b.syncClock(); err != nil {
		return compare.Response{}, err
	}
	s := b.sessions[req.As]
	if s == nil {
		var err error
		if s, err = b.signIn(req.As); err != nil {
			return compare.Response{}, fmt.Errorf("sign in as %s: %w", req.As, err)
		}
		b.sessions[req.As] = s
	}
	path := strings.ReplaceAll(req.Path, "{ws}", env.Workspaces[req.As])
	var resp compare.Response
	var err error
	if req.Method == consentMethod {
		resp, err = b.consent(s, path, req.Body)
	} else {
		resp, err = b.send(s, req.Method, path, req.Body)
	}
	if err != nil {
		return resp, err
	}
	if len(resp.Body) > 0 {
		var v any
		switch {
		case b.rules.ignoresBody(path):
			resp.Body = []byte(`{"body":"<not compared>"}`)
		case json.Unmarshal(resp.Body, &v) == nil:
			resp.Body, _ = json.Marshal(b.rules.strip(v))
		default:
			// A text answer (a probe, a page) is compared byte for byte.
			resp.Body, _ = json.Marshal(map[string]string{"text": string(resp.Body)})
		}
	}
	return resp, nil
}

// State is the durable state after a step: every table the rules do not exclude. Background work
// the step set off is waited for first: the outbox must be empty and the dump must be the same
// twice in a row.
func (b *Backend) State(ctx context.Context, _ *compare.Env) (map[string]any, error) {
	var prev string
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := b.quiesced(ctx); err != nil {
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("background work did not finish: %w\n%s", err, tail(b.logs.String()))
			}
			time.Sleep(60 * time.Millisecond)
			continue
		}
		if sampled, err := b.sampleAtRest(ctx); err != nil {
			return nil, err
		} else if sampled {
			continue
		}
		st, err := DumpState(ctx, b.conn, b.rules, b.start, int64(b.env.Clock.Now()))
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(st)
		if string(raw) == prev {
			return st, nil
		}
		prev = string(raw)
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the durable state did not settle:\n%s", tail(b.logs.String()))
		}
		time.Sleep(60 * time.Millisecond)
	}
}

// sampleAtRest takes one monitoring sample when the clock has moved since the last one: it makes
// the held schedule due now, waits until the sample is stored (its slot is the instant), and holds
// the schedule again. The state it sees is the settled state of the step, the same in both
// backends. It reports whether it sampled, so the caller waits for the quiet again.
func (b *Backend) sampleAtRest(ctx context.Context) (bool, error) {
	now := int64(b.env.Clock.Now())
	if now <= b.sampledAt {
		return false, nil
	}
	if _, err := b.conn.Exec(ctx, `UPDATE scheduled_jobs SET enabled = 1, next_run_at = $1 WHERE schedule_key = 'monitoring-sample'`, now); err != nil {
		return false, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var n int
		if err := b.conn.QueryRow(ctx, `SELECT count(*) FROM monitoring_state WHERE last_slot = $1`, now).Scan(&n); err != nil {
			return false, err
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("the monitoring sample did not run\n%s", tail(b.logs.String()))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := b.conn.Exec(ctx, `UPDATE scheduled_jobs SET enabled = 0 WHERE schedule_key = 'monitoring-sample'`); err != nil {
		return false, err
	}
	b.sampledAt = now
	return true, nil
}

// quiesced is nil when no schedule is due and every queued job has run to its end: the state a
// step leaves is then complete. Jobs are found in the outbox; each must be published and have an
// execution record that is not still running.
func (b *Backend) quiesced(ctx context.Context) error {
	ignore := b.rules.QuiesceIgnore
	if ignore == "" {
		ignore = "^$"
	}
	var due, open int
	if err := b.conn.QueryRow(ctx, `SELECT count(*) FROM scheduled_jobs WHERE enabled = 1 AND next_run_at <= $1 AND schedule_key !~ $2`,
		int64(b.env.Clock.Now()), "^grants-rotate-keys$").Scan(&due); err != nil {
		return err
	}
	if due > 0 {
		return fmt.Errorf("%d schedules are due", due)
	}
	if err := b.conn.QueryRow(ctx, `SELECT count(*) FROM outbox o WHERE o.idempotency_key !~ $1 AND (o.status <> 'published'
		OR NOT EXISTS (SELECT 1 FROM job_executions j WHERE j.job_id = o.event_id AND j.status <> 'running'))`, ignore).Scan(&open); err != nil {
		return err
	}
	if open > 0 {
		return fmt.Errorf("%d queued jobs have not finished", open)
	}
	// A job put off for a retry whose time has come but that no worker has taken yet has an
	// execution record that is not running, so the check above counts it as finished.
	var retrying int
	if err := b.conn.QueryRow(ctx, `SELECT count(*) FROM job_executions j WHERE j.status = 'retry' AND j.retry_at <= $1
		AND NOT EXISTS (SELECT 1 FROM job_executions n WHERE n.job_id = j.job_id AND n.attempt > j.attempt)`,
		int64(b.env.Clock.Now())).Scan(&retrying); err != nil {
		return err
	}
	if retrying > 0 {
		return fmt.Errorf("%d retries are due", retrying)
	}
	return nil
}

// Facts reports the private messages the backend sent, in order, in one shape for both.
func (b *Backend) Facts(ctx context.Context, _ *compare.Env) (map[string]any, error) {
	var dms []any
	if b.kind == Rust {
		resp, err := b.client.Get(b.control + "/dms")
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if err := json.NewDecoder(resp.Body).Decode(&dms); err != nil {
			return nil, err
		}
	} else {
		dms = b.dc.messages()
	}
	if dms == nil {
		dms = []any{}
	}
	// The order of two messages to different people is the order two concurrent send workers
	// finished in; the order of one person's messages is kept.
	sort.SliceStable(dms, func(i, j int) bool { return dmUser(dms[i]) < dmUser(dms[j]) })
	return map[string]any{"direct_messages": dms, "sde_requests": b.sde.requests()}, nil
}

func dmUser(m any) string {
	if mm, ok := m.(map[string]any); ok {
		u, _ := mm["user"].(string)
		return u
	}
	return ""
}

// discordRecorder stands in for Discord for a Go backend: it answers like Discord and records the
// private messages, in the same shape the Rust recorder reports them.
type discordRecorder struct {
	srv  *httptest.Server
	mu   sync.Mutex
	sent []any
	// channels maps the channel id handed out to the user it was opened for.
	channels map[string]string
	next     int
}

func newDiscordRecorder(tb testing.TB) *discordRecorder {
	d := &discordRecorder{channels: map[string]string{}}
	d.srv = httptest.NewServer(http.HandlerFunc(d.serve))
	tb.Cleanup(d.srv.Close)
	return d
}

func (d *discordRecorder) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPut:
		_, _ = w.Write([]byte(`[]`))
	case r.URL.Path == "/users/@me/channels":
		d.next++
		ch := fmt.Sprintf("%d", 900+d.next)
		d.channels[ch], _ = body["recipient_id"].(string)
		_, _ = fmt.Fprintf(w, `{"id":%q}`, ch)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		ch := parts[len(parts)-2]
		d.sent = append(d.sent, shapeDM(d.channels[ch], body))
		_, _ = w.Write([]byte(`{"id":"901"}`))
	default:
		w.WriteHeader(404)
	}
}

func (d *discordRecorder) messages() []any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]any(nil), d.sent...)
}

// shapeDM puts a Discord message body in the shape the Rust recorder reports: user, title, body
// and the buttons' ids and labels.
func shapeDM(user string, body map[string]any) map[string]any {
	out := map[string]any{"user": user, "title": "", "body": "", "actions": []any{}}
	if embeds, ok := body["embeds"].([]any); ok && len(embeds) > 0 {
		if e, ok := embeds[0].(map[string]any); ok {
			out["title"], _ = e["title"].(string)
			out["body"], _ = e["description"].(string)
		}
	} else if c, ok := body["content"].(string); ok {
		out["body"] = c
	}
	var actions []any
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			if id, ok := x["custom_id"].(string); ok {
				label, _ := x["label"].(string)
				actions = append(actions, map[string]any{"id": id, "label": label})
			}
			if c, ok := x["components"]; ok {
				walk(c)
			}
		}
	}
	walk(body["components"])
	if actions != nil {
		out["actions"] = actions
	}
	return out
}
