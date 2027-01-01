package redisstate_test

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestASessionAndItsScopeIndexExpire(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	if _, err := s.CreateSession(ctx, "d1", "ws1", "p", time.Hour); err != nil {
		t.Fatal(err)
	}
	keys, _ := ns.Client.Keys(ctx, ns.Prefix+":*").Result()
	if len(keys) != 2 {
		t.Fatalf("keys %v, want the session and its scope index", keys)
	}
	for _, k := range keys {
		if ttl := ns.Client.PTTL(ctx, k).Val(); ttl <= 0 || ttl > time.Hour {
			t.Errorf("%s ttl %v", k, ttl)
		}
	}
}

func TestExpiredSessionsArePrunedFromTheScopeIndexWhenTheScopeSignsInAgain(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	for _, d := range []string{"old1", "old2"} {
		if _, err := s.CreateSession(ctx, d, "ws1", d, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	// Redis expires the session keys on its own clock; the index entries would stay behind.
	ns.Client.Del(ctx, ns.Prefix+":session:old1", ns.Prefix+":session:old2")
	if _, err := s.CreateSession(ctx, "new", "ws1", "new", time.Hour); err != nil {
		t.Fatal(err)
	}
	members, _ := ns.Client.SMembers(ctx, ns.Prefix+":session-scope:ws1").Result()
	if len(members) != 1 || members[0] != "new" {
		t.Fatalf("the index still lists expired sessions: %v", members)
	}
}

func TestSigningOutOneSessionLeavesTheOthersOfTheScopeIndexed(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	for _, d := range []string{"a", "b"} {
		if _, err := s.CreateSession(ctx, d, "ws1", d, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeSession(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RevokeScope(ctx, "ws1"); err != nil || n != 1 {
		t.Fatalf("revoked %d %v, want only the remaining session", n, err)
	}
}

func TestEphemeralAndCounterKeysLiveInTheNamespace(t *testing.T) {
	s, ns := setup(t)
	ctx := context.Background()
	_, _ = s.Put(ctx, "k", "v", time.Minute)
	_, _ = s.Increment(ctx, "c", time.Minute)
	_, _ = s.CreateSession(ctx, "d", "ws", "p", time.Minute)
	// The server may be shared with other test packages, so look for this namespace's keys and for
	// the bare names the store must never write, not at every key.
	keys, _ := ns.Client.Keys(ctx, ns.Prefix+"*").Result()
	if len(keys) < 4 {
		t.Fatalf("keys %v", keys)
	}
	for _, bare := range []string{"k", "c", "d", "session:d"} {
		if n, _ := ns.Client.Exists(ctx, bare).Result(); n != 0 {
			t.Errorf("the key %q was written outside the namespace %q", bare, ns.Prefix)
		}
	}
}

func TestConcurrentIncrementsNeverLoseACount(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	const n = 64
	seen := make(chan uint64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := s.Increment(ctx, "rate", time.Minute)
			if err != nil {
				t.Error(err)
			}
			seen <- v
		}()
	}
	wg.Wait()
	close(seen)
	got := map[uint64]bool{}
	for v := range seen {
		got[v] = true
	}
	for want := uint64(1); want <= n; want++ {
		if !got[want] {
			t.Fatalf("count %d was never returned: increments were lost or repeated", want)
		}
	}
}
