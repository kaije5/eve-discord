package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestNoArgumentsStartTheService(t *testing.T) {
	cmd, err := command(nil)
	if err != nil || cmd != "serve" {
		t.Fatalf("%q %v", cmd, err)
	}
}

func TestTheRemovedDBCommandsAndAnyOtherArgumentAreRefused(t *testing.T) {
	if _, err := command([]string{"db", "backup", "a", "b"}); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("db: %v", err)
	}
	if _, err := command([]string{"--help"}); err == nil || !strings.Contains(err.Error(), "--help") {
		t.Fatalf("--help: %v", err)
	}
}

func TestMissingConfigurationExitsNonZeroNamingTheKeyOnly(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), nil, []string{"EVE_COMPANION__DATABASE__URL=postgres://u:pw-canary@h/db"}, &out, &errb)
	if code == 0 || !strings.Contains(errb.String(), "EVE_COMPANION__APP__ENVIRONMENT") || strings.Contains(errb.String(), "pw-canary") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
}

func TestRunServesUntilCancelledThenExitsZero(t *testing.T) {
	db, ns := pgtest.NewEmpty(t), redistest.New(t)
	p := "EVE_COMPANION__"
	environ := []string{
		p + "APP__ENVIRONMENT=test", p + "APP__BIND_ADDR=127.0.0.1:0", p + "APP__PUBLIC_BASE_URL=http://localhost:8080",
		p + "DISCORD__APPLICATION_ID=1", p + "DISCORD__BOT_TOKEN=t", p + "EVE__CLIENT_ID=i", p + "EVE__CLIENT_SECRET=s",
		p + "EVE__REDIRECT_URI=http://localhost:8080/auth/callback", p + "DATABASE__URL=" + db.URL,
		p + "REDIS__URL=" + ns.URL, p + "REDIS__KEY_NAMESPACE=" + ns.Prefix,
		p + "SECURITY__ENCRYPTION_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		p + "DATABASE__MIGRATIONS_DIR=../../../migrations/postgres",
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb syncBuf
	done := make(chan int, 1)
	go func() { done <- run(ctx, nil, environ, &out, &errb) }()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(errb.String()+out.String(), "listening") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit")
	}
}

func TestHealthcheckProbesLivenessOnTheConfiguredPort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	// A wildcard bind address is probed through loopback.
	for _, bind := range []string{fmt.Sprintf("0.0.0.0:%d", port), fmt.Sprintf("127.0.0.1:%d", port), fmt.Sprintf("[::]:%d", port)} {
		if err := healthcheck(context.Background(), "", []string{"EVE_COMPANION__APP__BIND_ADDR=" + bind}); err != nil {
			t.Errorf("%s: %v", bind, err)
		}
	}
	if err := healthcheck(context.Background(), "", []string{"EVE_COMPANION__APP__BIND_ADDR=127.0.0.1:1"}); err == nil {
		t.Error("an unreachable service reported healthy")
	}
	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	if err := healthcheck(context.Background(), "", []string{"EVE_COMPANION__APP__BIND_ADDR=" + bad.Listener.Addr().String()}); err == nil {
		t.Error("a non-200 answer reported healthy")
	}
}

// The server reads its bind address from .env as well as the process environment; the probe must
// ask the same places, with the environment winning, or a healthy server is reported dead.
func TestHealthcheckReadsTheBindAddressFromDotenvLikeTheServerDoes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer srv.Close()
	dotenv := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(dotenv, []byte("# local\nEVE_COMPANION__APP__BIND_ADDR="+srv.Listener.Addr().String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := healthcheck(context.Background(), dotenv, nil); err != nil {
		t.Fatalf("the address in .env was ignored: %v", err)
	}
	if err := healthcheck(context.Background(), dotenv, []string{"EVE_COMPANION__APP__BIND_ADDR=127.0.0.1:1"}); err == nil {
		t.Fatal("the process environment must win over .env")
	}
}

func TestHealthcheckIsAKnownCommand(t *testing.T) {
	if cmd, err := command([]string{"healthcheck"}); err != nil || cmd != "healthcheck" {
		t.Fatalf("%q %v", cmd, err)
	}
}

func testEnviron(db pgtest.Database, ns redistest.Namespace) []string {
	p := "EVE_COMPANION__"
	return []string{
		p + "APP__ENVIRONMENT=test", p + "APP__BIND_ADDR=127.0.0.1:0", p + "APP__PUBLIC_BASE_URL=http://localhost:8080",
		p + "DISCORD__APPLICATION_ID=1", p + "DISCORD__BOT_TOKEN=t", p + "EVE__CLIENT_ID=i", p + "EVE__CLIENT_SECRET=s",
		p + "EVE__REDIRECT_URI=http://localhost:8080/auth/callback", p + "DATABASE__URL=" + db.URL,
		p + "REDIS__URL=" + ns.URL, p + "REDIS__KEY_NAMESPACE=" + ns.Prefix,
		p + "SECURITY__ENCRYPTION_KEY=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		p + "DATABASE__MIGRATIONS_DIR=../../../migrations/postgres",
	}
}

func TestMigrateAppliesTheHistoryOnceAndReportsIt(t *testing.T) {
	db, ns := pgtest.NewEmpty(t), redistest.New(t)
	environ := testEnviron(db, ns)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"migrate"}, environ, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	// The shipped history, by version: a migration added or removed changes this list on purpose.
	ms, err := migrate.LoadDir("../../../migrations/postgres")
	if err != nil {
		t.Fatal(err)
	}
	var versions []int64
	for _, m := range ms {
		versions = append(versions, m.Version)
	}
	wantVersions := []int64{1, 2, 3, 10, 20, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 42, 43, 44, 45, 46, 50, 51, 52}
	if fmt.Sprint(versions) != fmt.Sprint(wantVersions) {
		t.Fatalf("shipped versions %v, want %v", versions, wantVersions)
	}
	n := len(wantVersions)
	if !strings.Contains(out.String(), fmt.Sprintf("migrate: applied %d of %d", n, n)) {
		t.Fatalf("stdout %q", out.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"migrate"}, environ, &out, &errb); code != 0 || !strings.Contains(out.String(), fmt.Sprintf("migrate: applied 0 of %d", n)) {
		t.Fatalf("second run: exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
}

func TestMigrateFailsNonZeroWithoutLeakingTheURL(t *testing.T) {
	db, ns := pgtest.NewEmpty(t), redistest.New(t)
	environ := append(testEnviron(db, ns), "EVE_COMPANION__DATABASE__URL=postgres://user:pw-canary@127.0.0.1:1/db")
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"migrate"}, environ, &out, &errb)
	if code == 0 || strings.Contains(errb.String()+out.String(), "pw-canary") || !strings.Contains(errb.String(), "migrations") {
		t.Fatalf("exit %d stderr %q", code, errb.String())
	}
}

func TestMigrateTakesNoFurtherArguments(t *testing.T) {
	if _, err := command([]string{"migrate", "--down"}); err == nil {
		t.Fatal("extra arguments must be refused")
	}
}

func TestWorkReportIsAKnownCommandWithoutArguments(t *testing.T) {
	if cmd, err := command([]string{"work-report"}); err != nil || cmd != "work-report" {
		t.Fatalf("%q %v", cmd, err)
	}
	if _, err := command([]string{"work-report", "--all"}); err == nil {
		t.Fatal("extra arguments must be refused")
	}
}

func TestWorkReportPrintsTheCountsAsJSONAndChangesNothing(t *testing.T) {
	db, ns := pgtest.NewEmpty(t), redistest.New(t)
	environ := testEnviron(db, ns)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"migrate"}, environ, &out, &errb); code != 0 {
		t.Fatalf("migrate: %s", errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"work-report"}, environ, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var rep struct {
		Outbox     []any `json:"outbox"`
		Executions []any `json:"executions"`
		Queues     struct {
			Available bool             `json:"available"`
			Depth     map[string]int64 `json:"depth"`
		} `json:"queues"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out.String())
	}
	if rep.Outbox == nil || rep.Executions == nil || !rep.Queues.Available || len(rep.Queues.Depth) != 7 {
		t.Fatalf("%s", out.String())
	}
	if strings.Contains(out.String(), ns.Prefix) || strings.Contains(out.String(), db.Name) {
		t.Fatalf("the report names the deployment: %s", out.String())
	}
}

func TestWorkReportWithoutAReachableRedisStillReportsPostgres(t *testing.T) {
	db, ns := pgtest.NewEmpty(t), redistest.New(t)
	environ := append(testEnviron(db, ns), "EVE_COMPANION__REDIS__URL=redis://127.0.0.1:1")
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"migrate"}, testEnviron(db, ns), &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"work-report"}, environ, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), `"available":false`) || strings.Contains(out.String(), "127.0.0.1") {
		t.Fatalf("%s", out.String())
	}
}
