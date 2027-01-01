package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

func tokenRig(t *testing.T) (*rig, func() error) {
	t.Helper()
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	return r, func() error {
		_, _, err := r.svc.AccessToken(context.Background(), as(ws), char(100))
		return err
	}
}

// A token is served from memory until 60 seconds before it expires, and refreshed from then on.
func TestATokenInsideTheSixtySecondMarginIsRefreshedAndOneOutsideIsNot(t *testing.T) {
	r, token := tokenRig(t)
	if err := token(); err != nil {
		t.Fatal(err)
	}
	// The fake EVE issues tokens that live 1199 seconds.
	r.clk.Advance(1199*time.Second - 61*time.Second)
	if err := token(); err != nil || r.sso.refreshes != 1 {
		t.Fatalf("61 s before expiry must still be served from memory: err=%v refreshes=%d", err, r.sso.refreshes)
	}
	r.clk.Advance(2 * time.Second)
	if err := token(); err != nil || r.sso.refreshes != 2 {
		t.Fatalf("59 s before expiry must refresh: err=%v refreshes=%d", err, r.sso.refreshes)
	}
}

// The lease a refresh takes is released whether EVE answered or not.
func TestTheRefreshLeaseIsReleasedAfterAFailedRefreshToo(t *testing.T) {
	r, token := tokenRig(t)
	if err := token(); err != nil {
		t.Fatal(err)
	}
	r.srv.TokenStatus = 503
	expire(r)
	if err := token(); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if len(r.leases.held) != 0 || len(r.leases.taken) != 2 {
		t.Fatalf("held %v taken %v", r.leases.held, r.leases.taken)
	}
}

// An access token lives in memory only: no table of the database holds it, in any form.
func TestTheAccessTokenIsWrittenToNoTable(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tok, _, err := r.svc.AccessToken(ctx, as(ws), char(100))
	if err != nil || len(tok.Reveal()) < 20 {
		t.Fatalf("token %v", err)
	}
	rows, err := r.raw.Query(ctx, `SELECT table_name::text FROM information_schema.tables WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 10 {
		t.Fatalf("the check must see the schema: %d tables", len(tables))
	}
	for _, n := range tables {
		var dump *string
		// The names come from the catalog, not from input.
		if err := r.raw.QueryRow(ctx, `SELECT string_agg(x::text, ' ') FROM "`+n+`" x`).Scan(&dump); err != nil {
			t.Fatal(err)
		}
		if dump != nil && strings.Contains(*dump, tok.Reveal()) {
			t.Fatalf("the access token is in %s", n)
		}
	}
}
