package pg

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// A runaway statement is cancelled by the server itself (statement_timeout), with the code a
// caller can recognise, and the pool stays usable afterwards.
func TestARunawayStatementIsCancelledByTheServer(t *testing.T) {
	p := open(t, func(c *Config) { c.StatementTimeout = 300 * time.Millisecond })
	ctx := context.Background()
	start := time.Now()
	_, err := p.pool.Exec(ctx, "SELECT pg_sleep(5)")
	if err == nil {
		t.Fatal("a 5s statement ran under a 300ms statement timeout")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v: the server did not cancel it", time.Since(start))
	}
	if Code(err) != "57014" {
		t.Fatalf("code %q, want 57014 (query_canceled): %v", Code(err), err)
	}
	if err := p.Ping(ctx); err != nil {
		t.Fatalf("pool unusable after a cancelled statement: %v", err)
	}
}

// A URL that does not parse is reported without echoing any part of it.
func TestAnUnparseableURLIsReportedWithoutEchoingIt(t *testing.T) {
	_, err := Open(context.Background(), Config{URL: secret.New("not a url hunter2-secret"), MaxConns: 1, AcquireTimeout: time.Second})
	if err == nil {
		t.Fatal("opened")
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "not a url") {
		t.Fatalf("error echoes the URL: %v", err)
	}
}
