package sessions_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/sessions"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisstate"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

func setup(t *testing.T) *sessions.Store {
	t.Helper()
	ns := redistest.New(t)
	rs, err := redisstate.New(ns.Client, ns.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	return sessions.New(rs)
}

func ws(t *testing.T, s string) id.Workspace {
	t.Helper()
	w, err := id.ParseWorkspace(s)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestSessionRecordRoundTripsAndRevokesByWorkspace(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	a := ws(t, "000000000000000000000000000000a1")
	b := ws(t, "000000000000000000000000000000b2")
	rec := application.SessionRecord{Workspace: a, ExpiresAt: 1_800_000_000_000}
	if ok, err := s.Create(ctx, "d1", rec, time.Hour); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if ok, _ := s.Create(ctx, "d1", rec, time.Hour); ok {
		t.Fatal("duplicate digest accepted")
	}
	got, found, err := s.Get(ctx, "d1")
	if err != nil || !found || got != rec {
		t.Fatalf("%+v %v %v", got, found, err)
	}
	_, _ = s.Create(ctx, "d2", application.SessionRecord{Workspace: b, ExpiresAt: 1}, time.Hour)
	if n, err := s.RevokeWorkspace(ctx, a); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if _, found, _ := s.Get(ctx, "d1"); found {
		t.Fatal("revoked session found")
	}
	if _, found, _ := s.Get(ctx, "d2"); !found {
		t.Fatal("other workspace's session revoked")
	}
	if err := s.Revoke(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnreadablePayloadIsAbsentNotAValidSession(t *testing.T) {
	ns := redistest.New(t)
	rs, _ := redisstate.New(ns.Client, ns.Prefix)
	ctx := context.Background()
	if _, err := rs.CreateSession(ctx, "bad", "scope", "not json", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, found, err := sessions.New(rs).Get(ctx, "bad"); found || err != nil {
		t.Fatalf("%v %v", found, err)
	}
}
