package app_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

const p = "EVE_COMPANION__"

type env struct {
	db  pgtest.Database
	ns  redistest.Namespace
	log *syncBuffer
}

// syncBuffer is a log sink that background workers write to while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func setup(t *testing.T) env {
	t.Helper()
	return env{db: pgtest.NewEmpty(t), ns: redistest.New(t), log: &syncBuffer{}}
}

func (e env) config(t *testing.T, kv ...string) *config.Config {
	t.Helper()
	m := map[string]string{
		p + "APP__ENVIRONMENT": "test", p + "APP__BIND_ADDR": "127.0.0.1:0", p + "APP__PUBLIC_BASE_URL": "http://localhost:8080",
		p + "DISCORD__APPLICATION_ID": "111", p + "DISCORD__BOT_TOKEN": "bot-canary-token",
		p + "EVE__CLIENT_ID": "id", p + "EVE__CLIENT_SECRET": "eve-canary-secret", p + "EVE__REDIRECT_URI": "http://localhost:8080/auth/callback",
		p + "DATABASE__URL": e.db.URL, p + "DATABASE__MIGRATIONS_DIR": "../../../migrations/postgres",
		p + "REDIS__URL": e.ns.URL, p + "REDIS__KEY_NAMESPACE": e.ns.Prefix,
		p + "SECURITY__ENCRYPTION_KEY":   "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		p + "APP__SHUTDOWN_TIMEOUT_SECS": "2",
	}
	for i := 0; i < len(kv); i += 2 {
		m[p+kv[i]] = kv[i+1]
	}
	var pairs []config.Pair
	for k, v := range m {
		pairs = append(pairs, config.Pair{Key: k, Value: v})
	}
	c, err := config.FromPairs(pairs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (e env) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func start(t *testing.T, e env, cfg *config.Config) (*app.Running, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.Start(ctx, cfg, e.logger())
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	return r, cancel
}

func get(t *testing.T, r *app.Running, path string) (int, string) {
	t.Helper()
	resp, err := http.Get("http://" + r.Addr().String() + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestStartServesProbesAndMetricsThenStopsGracefully(t *testing.T) {
	e := setup(t)
	r, cancel := start(t, e, e.config(t))
	if code, body := get(t, r, "/healthz"); code != 200 || body != "ok" {
		t.Fatalf("healthz %d %q", code, body)
	}
	if code, body := get(t, r, "/readyz"); code != 200 || body != "ready" {
		t.Fatalf("readyz %d %q", code, body)
	}
	code, body := get(t, r, "/metrics")
	if code != 200 || !strings.Contains(body, "db_pool_max_connections") {
		t.Fatalf("metrics %d %q", code, body)
	}
	cancel()
	done := make(chan error, 1)
	go func() { done <- r.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
}

func TestReadyzFailsNamingPostgresWhenTheDatabaseGoesAway(t *testing.T) {
	e := setup(t)
	r, _ := start(t, e, e.config(t))
	conn := pgtest.Admin(t)
	if _, err := conn.Exec(context.Background(), "DROP DATABASE "+e.db.Name+" WITH (FORCE)"); err != nil {
		t.Fatal(err)
	}
	code, body := get(t, r, "/readyz")
	if code != 503 || body != "not ready: postgres" {
		t.Fatalf("%d %q", code, body)
	}
	if code, _ := get(t, r, "/healthz"); code != 200 {
		t.Fatal("liveness must not depend on PostgreSQL")
	}
}

func TestStartRefusesAnEnabledFeatureTheBuildDoesNotProvide(t *testing.T) {
	e := setup(t)
	cfg := e.config(t, "WEB__ENABLED", "true", "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true", "CONTRACTS__ENABLED", "true", "LOGISTICS__ENABLED", "true", "INDUSTRY__ENABLED", "true", "COLONIES__ENABLED", "true", "FINANCE__ENABLED", "true", "PLANNING__ENABLED", "true")
	// After G05 wave D every feature of the configuration is built.
	if missing := app.Unsupported(cfg); len(missing) != 0 {
		t.Fatalf("features the build does not provide: %v", missing)
	}
	// The refusal still works for a feature that is switched on but not built.
	defer app.WithoutFeature("planning")()
	_, err := app.Start(context.Background(), cfg, e.logger())
	if err == nil || !strings.Contains(err.Error(), "planning") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "web") || strings.Contains(err.Error(), "grants") || strings.Contains(err.Error(), "inventory") || strings.Contains(err.Error(), "contracts") || strings.Contains(err.Error(), "logistics") {
		t.Fatalf("features that are provided must not be reported: %v", err)
	}
}

func TestStartFailsFastNamingTheDependencyAndNeverLeakingSecrets(t *testing.T) {
	e := setup(t)
	cfg := e.config(t, "DATABASE__URL", "postgres://user:db-canary-pass@127.0.0.1:1/db")
	_, err := app.Start(context.Background(), cfg, e.logger())
	if err == nil || !strings.Contains(err.Error(), "postgres") {
		t.Fatalf("err = %v", err)
	}
	cfg = e.config(t, "REDIS__URL", "redis://:redis-canary-pass@127.0.0.1:1")
	_, err = app.Start(context.Background(), cfg, e.logger())
	if err == nil || !strings.Contains(err.Error(), "redis") {
		t.Fatalf("err = %v", err)
	}
	for _, s := range []string{err.Error(), e.log.String()} {
		for _, canary := range []string{"canary", "127.0.0.1"} {
			if strings.Contains(s, canary) {
				t.Errorf("leaks %q: %s", canary, s)
			}
		}
	}
}

func TestWebShellIsServedWhenEnabledAndStartFailsWithoutIt(t *testing.T) {
	e := setup(t)
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, _ := start(t, e, e.config(t, "WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist))
	if code, body := get(t, r, "/app/today"); code != 200 || !strings.Contains(body, "shell") {
		t.Fatalf("shell %d %q", code, body)
	}
	if code, body := get(t, r, "/api/v1/nothing-here"); code != 404 || body != `{"error":"not_found"}` {
		t.Fatalf("api fallback %d %q", code, body)
	}
	if code, body := get(t, r, "/api/v1/me"); code != 401 || body != `{"error":"unauthenticated"}` {
		t.Fatalf("a request without a session must be refused: %d %q", code, body)
	}
	if code, _ := get(t, r, "/api/v1/monitoring/overview"); code != 404 {
		t.Fatalf("monitoring without an authorizer must not exist: %d", code)
	}
	if _, err := app.Start(context.Background(), e.config(t, "WEB__ENABLED", "true", "WEB__ASSETS_DIR", filepath.Join(dist, "missing")), e.logger()); err == nil {
		t.Fatal("started without the web assets")
	}
}

func TestWebDisabledServesNoShellAndNoAPIFallback(t *testing.T) {
	e := setup(t)
	r, _ := start(t, e, e.config(t))
	for _, path := range []string{"/app/", "/api/v1/me"} {
		if code, body := get(t, r, path); code != 404 || strings.Contains(body, "not_found") {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
}

func TestStartedSecretsNeverReachTheLog(t *testing.T) {
	e := setup(t)
	start(t, e, e.config(t))
	for _, canary := range []string{"bot-canary-token", "eve-canary-secret", "MDEyMzQ1", "postgres://", "redis://"} {
		if strings.Contains(e.log.String(), canary) {
			t.Errorf("log contains %q", canary)
		}
	}
}

func appliedMigrations(t *testing.T, e env) int {
	t.Helper()
	conn := pgtest.Connect(t, e.db)
	var absent bool
	if err := conn.QueryRow(context.Background(), `SELECT to_regclass('_sqlx_migrations') IS NULL`).Scan(&absent); err != nil {
		t.Fatal(err)
	}
	if absent {
		return 0
	}
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM _sqlx_migrations WHERE success`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStartMigratesAnEmptyDatabaseByDefault(t *testing.T) {
	e := setup(t)
	r, _ := start(t, e, e.config(t))
	shipped, err := filepath.Glob("../../../migrations/postgres/*.sql")
	if err != nil || len(shipped) == 0 {
		t.Fatalf("shipped migrations %v: %v", shipped, err)
	}
	if n := appliedMigrations(t, e); n != len(shipped) {
		t.Fatalf("%d migrations applied, want the %d shipped", n, len(shipped))
	}
	// The planning migrations sit below 0050 in the history; look each up by version.
	conn := pgtest.Connect(t, e.db)
	for _, v := range []int{32, 33, 34, 35, 36, 37, 38, 39} {
		var ok bool
		if err := conn.QueryRow(context.Background(), `SELECT success FROM _sqlx_migrations WHERE version = $1`, v).Scan(&ok); err != nil || !ok {
			t.Fatalf("migration %d is not recorded as applied (%v, %v)", v, ok, err)
		}
	}
	if code, _ := get(t, r, "/readyz"); code != 200 {
		t.Fatalf("readyz %d", code)
	}
	if !strings.Contains(e.log.String(), `"migration applied"`) {
		t.Fatalf("the log does not show the migrations:\n%s", e.log.String())
	}
}

func TestAServerThatDoesNotOwnTheSchemaRefusesAnUnmigratedDatabase(t *testing.T) {
	e := setup(t)
	_, err := app.Start(context.Background(), e.config(t, "DATABASE__MIGRATE_ON_START", "false"), e.logger())
	if err == nil || !strings.Contains(err.Error(), "companion migrate") {
		t.Fatalf("err = %v, want a refusal that names the migrate command", err)
	}
	if n := appliedMigrations(t, e); n != 0 {
		t.Fatalf("a verify-only start applied %d migrations", n)
	}
}

func TestAServerThatDoesNotOwnTheSchemaStartsOnAMigratedDatabase(t *testing.T) {
	e := setup(t)
	_, cancel := start(t, e, e.config(t)) // the designated migrator
	cancel()
	e2 := e
	e2.log = &syncBuffer{}
	r, _ := start(t, e2, e.config(t, "DATABASE__MIGRATE_ON_START", "false"))
	if code, _ := get(t, r, "/readyz"); code != 200 {
		t.Fatalf("readyz %d", code)
	}
	if strings.Contains(e2.log.String(), `"migration applied"`) {
		t.Fatal("a verify-only start applied a migration")
	}
}

func TestStartRefusesMigrationFilesThatDifferFromTheBuild(t *testing.T) {
	e := setup(t)
	dir := t.TempDir()
	src, _ := filepath.Glob("../../../migrations/postgres/*.sql")
	for _, f := range src {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(filepath.Base(f), "0002_") {
			b = append(b, []byte("\n-- edited\n")...)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := app.Start(context.Background(), e.config(t, "DATABASE__MIGRATIONS_DIR", dir), e.logger())
	if err == nil || !strings.Contains(err.Error(), "version 2 was changed") {
		t.Fatalf("err = %v", err)
	}
	if n := appliedMigrations(t, e); n != 0 {
		t.Fatalf("%d migrations applied from edited files", n)
	}
}
