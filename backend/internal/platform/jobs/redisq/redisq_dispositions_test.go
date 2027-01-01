package redisq_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

func TestPromotionMovesAtMostTheLimitAndLeavesTheRestDelayed(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		if err := r.q.Delay(ctx, jobs.Notifications, env(i), clock.Millis(i)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.q.PromoteDue(ctx, 10, 2); err != nil || n != 2 {
		t.Fatalf("promoted %d %v, want 2", n, err)
	}
	if left, _ := r.q.Delayed(ctx); left != 3 {
		t.Fatalf("%d still delayed, want 3", left)
	}
}

func TestALeaseCarriesATTLSoADeadHolderFreesIt(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if _, ok, err := r.lease.Acquire(ctx, "job:ttl", time.Minute); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	ttl := r.ns.Client.PTTL(ctx, r.keys.Lease("job:ttl")).Val()
	if ttl <= 0 || ttl > time.Minute {
		t.Fatalf("lease ttl %v", ttl)
	}
	held, _, _ := r.lease.Acquire(ctx, "job:renew2", time.Second)
	if ok, err := held.Renew(ctx, time.Hour); err != nil || !ok {
		t.Fatalf("renew %v %v", ok, err)
	}
	if ttl := r.ns.Client.PTTL(ctx, r.keys.Lease("job:renew2")).Val(); ttl < 59*time.Minute {
		t.Fatalf("renew did not extend the lease: %v", ttl)
	}
}

func TestPublishingNeverTrimsUnfinishedEntries(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	const n = 300
	for i := 1; i <= n; i++ {
		if err := r.q.Publish(ctx, jobs.Maintenance, env(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := r.q.Depth(ctx, jobs.Maintenance); got != n {
		t.Fatalf("depth %d after %d publishes", got, n)
	}
	if xlen := r.ns.Client.XLen(ctx, r.keys.Stream(jobs.Maintenance)).Val(); xlen != n {
		t.Fatalf("stream length %d: entries were trimmed", xlen)
	}
}
