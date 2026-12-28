package redisstate_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/redisstate"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

func setup(t *testing.T) (*redisstate.Store, redistest.Namespace) {
	t.Helper()
	ns := redistest.New(t)
	s, err := redisstate.New(ns.Client, ns.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	return s, ns
}

func TestNewRejectsAnEmptyNamespace(t *testing.T) {
	ns := redistest.New(t)
	if _, err := redisstate.New(ns.Client, "  "); err == nil {
		t.Fatal("empty namespace accepted")
	}
}

func TestOneTimeValueIsStoredOnceAndTakenByExactlyOneCaller(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if ok, err := s.Put(ctx, "login:abc", "payload", time.Minute); err != nil || !ok {
		t.Fatalf("put %v %v", ok, err)
	}
	if ok, err := s.Put(ctx, "login:abc", "other", time.Minute); err != nil || ok {
		t.Fatalf("second put must not overwrite: %v %v", ok, err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, found, err := s.Take(ctx, "login:abc")
			if err != nil {
				t.Error(err)
			}
			if found {
				if v != "payload" {
					t.Errorf("value %q", v)
				}
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d callers got the value", wins.Load())
	}
	if _, found, _ := s.Take(ctx, "login:abc"); found {
		t.Fatal("value readable twice")
	}
}

func TestOneTimeValueExpires(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	if _, err := s.Put(ctx, "k", "v", 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	// Redis keeps its own clock, so expiry is checked through the stored TTL, not by waiting.
	keys, _ := ns.Client.Keys(ctx, ns.Prefix+":*").Result()
	if len(keys) != 1 {
		t.Fatalf("keys %v", keys)
	}
	if ttl := ns.Client.PTTL(ctx, keys[0]).Val(); ttl <= 0 || ttl > 5*time.Minute {
		t.Fatalf("ttl %v", ttl)
	}
}

func TestCounterCountsUpAndKeepsItsFirstExpiry(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	for want := uint64(1); want <= 3; want++ {
		n, err := s.Increment(ctx, "rate:x", time.Minute)
		if err != nil || n != want {
			t.Fatalf("increment %d: %d %v", want, n, err)
		}
	}
	keys, _ := ns.Client.Keys(ctx, ns.Prefix+":*").Result()
	first := ns.Client.PTTL(ctx, keys[0]).Val()
	if _, err := s.Increment(ctx, "rate:x", time.Hour); err != nil {
		t.Fatal(err)
	}
	if after := ns.Client.PTTL(ctx, keys[0]).Val(); after > first {
		t.Fatalf("a later increment extended the window: %v -> %v", first, after)
	}
}

func TestSessionRoundTripAndRevoke(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if ok, err := s.CreateSession(ctx, "d1", "ws1", "payload-1", time.Hour); err != nil || !ok {
		t.Fatalf("create %v %v", ok, err)
	}
	if ok, _ := s.CreateSession(ctx, "d1", "ws1", "other", time.Hour); ok {
		t.Fatal("create overwrote an existing session")
	}
	p, found, err := s.GetSession(ctx, "d1")
	if err != nil || !found || p != "payload-1" {
		t.Fatalf("get %q %v %v", p, found, err)
	}
	if _, found, _ := s.GetSession(ctx, "unknown"); found {
		t.Fatal("unknown digest found")
	}
	if err := s.RevokeSession(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.GetSession(ctx, "d1"); found {
		t.Fatal("revoked session still found")
	}
	if err := s.RevokeSession(ctx, "d1"); err != nil {
		t.Fatalf("revoking twice must be fine: %v", err)
	}
}

func TestRevokeScopeEndsEverySessionOfThatScopeOnly(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	for _, d := range []string{"a1", "a2", "a3"} {
		if _, err := s.CreateSession(ctx, d, "wsA", d, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateSession(ctx, "b1", "wsB", "b1", time.Hour); err != nil {
		t.Fatal(err)
	}
	n, err := s.RevokeScope(ctx, "wsA")
	if err != nil || n != 3 {
		t.Fatalf("revoked %d %v", n, err)
	}
	for _, d := range []string{"a1", "a2", "a3"} {
		if _, found, _ := s.GetSession(ctx, d); found {
			t.Fatalf("%s survived", d)
		}
	}
	if _, found, _ := s.GetSession(ctx, "b1"); !found {
		t.Fatal("other scope lost its session")
	}
	if n, _ := s.RevokeScope(ctx, "wsA"); n != 0 {
		t.Fatalf("second revoke %d", n)
	}
}

func TestRevokedSessionLeavesNoIndexEntryBehind(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	_, _ = s.CreateSession(ctx, "d1", "ws1", "p", time.Hour)
	_ = s.RevokeSession(ctx, "d1")
	if keys, _ := ns.Client.Keys(ctx, ns.Prefix+":*").Result(); len(keys) != 0 {
		t.Fatalf("leftover keys %v", keys)
	}
}

func TestEverythingSurvivesNoRedisWipeAsDenial(t *testing.T) {
	// A flushed Redis forgets sessions: they read as absent, never as valid.
	s, ns := setup(t)
	ctx := context.Background()
	_, _ = s.CreateSession(ctx, "d1", "ws1", "p", time.Hour)
	ns.Wipe(ctx)
	if _, found, err := s.GetSession(ctx, "d1"); found || err != nil {
		t.Fatalf("after wipe: %v %v", found, err)
	}
}
