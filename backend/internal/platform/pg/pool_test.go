package pg

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

func open(t *testing.T, mod func(*Config)) *Pool {
	t.Helper()
	db := pgtest.NewEmpty(t)
	cfg := Config{URL: secret.New(db.URL), MaxConns: 4, AcquireTimeout: 2 * time.Second,
		StatementTimeout: 7 * time.Second, LockTimeout: 3 * time.Second, IdleInTxTimeout: 11 * time.Second}
	if mod != nil {
		mod(&cfg)
	}
	p, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestOpenPingsAndAppliesTheServerSideTimeouts(t *testing.T) {
	p := open(t, nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"statement_timeout": "7s", "lock_timeout": "3s", "idle_in_transaction_session_timeout": "11s", "application_name": "eve-companion"}
	for name, w := range want {
		var got string
		if err := p.pool.QueryRow(context.Background(), "SELECT current_setting($1)", name).Scan(&got); err != nil || got != w {
			t.Errorf("%s = %q (%v), want %q", name, got, err, w)
		}
	}
}

func TestOpenFailureNamesTheCauseButNeverTheURL(t *testing.T) {
	cases := map[string]string{
		"unreachable": "postgres://user:hunter2-canary@127.0.0.1:1/db",
		"bad scheme":  "mysql://user:hunter2-canary@127.0.0.1:5432/db",
	}
	for name, u := range cases {
		_, err := Open(context.Background(), Config{URL: secret.New(u), MaxConns: 1, AcquireTimeout: time.Second})
		if err == nil {
			t.Fatalf("%s: opened", name)
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: error leaks: %v", name, err)
		}
	}
}

func TestTheWrongPasswordIsReportedAsAuthenticationFailure(t *testing.T) {
	db := pgtest.NewEmpty(t)
	bad := strings.Replace(db.URL, "://", "://nosuchrole:wrong@", 1)
	if i := strings.Index(db.URL, "@"); i >= 0 { // replace existing credentials
		bad = "postgres://nosuchrole:wrong" + db.URL[i:]
	}
	_, err := Open(context.Background(), Config{URL: secret.New(bad), MaxConns: 1, AcquireTimeout: time.Second})
	if err == nil || !strings.Contains(err.Error(), "authentication") || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err = %v", err)
	}
}

func TestThePoolIsBoundedAndAnExhaustedPoolTimesOut(t *testing.T) {
	p := open(t, func(c *Config) { c.MaxConns = 2; c.AcquireTimeout = 50 * time.Millisecond })
	ctx := context.Background()
	a, err := p.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.acquire(ctx); !errors.Is(err, ErrAcquireTimeout) {
		t.Fatalf("third acquire: %v", err)
	}
	a.Release()
	b.Release()
	c, err := p.acquire(ctx)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	c.Release()
}

func TestMetricsExposePoolSizeStateAndAcquireWait(t *testing.T) {
	p := open(t, nil)
	if err := p.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	var prom observe.Prom
	p.RenderMetrics(context.Background(), &prom)
	out := prom.String()
	for _, want := range []string{"db_pool_max_connections 4", `db_pool_connections{state="idle"}`, `db_pool_connections{state="in_use"}`,
		"db_acquire_duration_seconds_count", `db_transaction_rollbacks_total{cause="deadlock"}`, "db_transaction_retries_total"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}
