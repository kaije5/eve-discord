package redisq_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/redisq"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

type rig struct {
	ns    redistest.Namespace
	keys  jobs.Keys
	q     *redisq.Queues
	lease *redisq.Leases
}

func setup(t *testing.T) rig {
	t.Helper()
	ns := redistest.New(t)
	c, err := redisx.Open(context.Background(), redisx.Config{URL: secret.New(ns.URL)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	keys, err := jobs.NewKeys(ns.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	r := rig{ns: ns, keys: keys, q: redisq.NewQueues(c.Redis(), keys), lease: redisq.NewLeases(c.Redis(), keys)}
	if err := r.q.EnsureGroups(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func env(n int) job.Envelope {
	return job.Envelope{JobID: uuid(n), JobType: "SendNotification", SchemaVersion: 1, CreatedAt: 1, ScheduledFor: 1,
		CorrelationID: uuid(1000 + n), IdempotencyKey: fmt.Sprintf("k%d", n), Payload: json.RawMessage(`{"n":1}`)}
}

func TestEnsureGroupsCreatesEveryQueueAndCanBeRepeated(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.q.EnsureGroups(ctx); err != nil {
		t.Fatalf("second call: %v", err)
	}
	for _, q := range jobs.AllQueues {
		if n, err := r.q.Depth(ctx, q); err != nil || n != 0 {
			t.Fatalf("%s depth %d err %v", q, n, err)
		}
	}
}

func TestAMessageIsPublishedReadOnceCountedAndDeletedByItsAck(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.q.Publish(ctx, jobs.Notifications, env(1)); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.q.Depth(ctx, jobs.Notifications); n != 1 {
		t.Fatalf("depth %d", n)
	}
	got, err := r.q.Read(ctx, jobs.Notifications, "w", 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("read %v %v", got, err)
	}
	var back job.Envelope
	if err := json.Unmarshal([]byte(got[0].Raw), &back); err != nil || back.JobID != uuid(1) || got[0].DeliveryCount != 1 || got[0].Queue != jobs.Notifications {
		t.Fatalf("%+v %v", got[0], err)
	}
	if again, _ := r.q.Read(ctx, jobs.Notifications, "w", 10); len(again) != 0 {
		t.Fatalf("a delivered message was read again: %+v", again)
	}
	if n, _ := r.q.Depth(ctx, jobs.Notifications); n != 1 {
		t.Fatalf("a pending message must still count as outstanding, depth %d", n)
	}
	if err := r.q.Ack(ctx, got[0]); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.q.Depth(ctx, jobs.Notifications); n != 0 {
		t.Fatalf("an acknowledged message stayed in the stream: depth %d", n)
	}
}

func TestReclaimTakesOverPendingMessagesPagesThemAndCountsDeliveries(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		_ = r.q.Publish(ctx, jobs.Maintenance, env(i))
	}
	first, _ := r.q.Read(ctx, jobs.Maintenance, "dead-worker", 10)
	if len(first) != 3 {
		t.Fatalf("read %d", len(first))
	}
	seen := map[string]int64{}
	cursor := "0-0"
	for pages := 0; pages < 5; pages++ {
		page, err := r.q.Reclaim(ctx, jobs.Maintenance, "worker", 0, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range page.Deliveries {
			seen[d.EntryID] = d.DeliveryCount
		}
		cursor = page.NextCursor
		if cursor == "0-0" {
			break
		}
	}
	if len(seen) != 3 {
		t.Fatalf("reclaimed %v, want all three across pages", seen)
	}
	for id, c := range seen {
		if c != 2 {
			t.Errorf("entry %s delivery count %d, want 2", id, c)
		}
	}
	// A minimum idle time that has not passed leaves them where they are.
	if page, _ := r.q.Reclaim(ctx, jobs.Maintenance, "worker", time.Hour, "0-0", 10); len(page.Deliveries) != 0 {
		t.Fatalf("reclaimed %d messages that were not idle", len(page.Deliveries))
	}
}

func TestAnEntryDeletedWhilePendingIsNotReturnedByReclaim(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_ = r.q.Publish(ctx, jobs.Maintenance, env(1))
	got, _ := r.q.Read(ctx, jobs.Maintenance, "w", 1)
	if err := r.ns.Client.XDel(ctx, r.keys.Stream(jobs.Maintenance), got[0].EntryID).Err(); err != nil {
		t.Fatal(err)
	}
	page, err := r.q.Reclaim(ctx, jobs.Maintenance, "w2", 0, "0-0", 10)
	if err != nil || len(page.Deliveries) != 0 {
		t.Fatalf("%+v %v", page, err)
	}
}

func TestDeadLetterCopiesTheMessageWithItsReasonAndAcknowledgesIt(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_ = r.q.Publish(ctx, jobs.AuthRefresh, env(1))
	got, _ := r.q.Read(ctx, jobs.AuthRefresh, "w", 1)
	if err := r.q.DeadLetter(ctx, got[0], "permanent_failure", 100); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.q.Depth(ctx, jobs.AuthRefresh); n != 0 {
		t.Fatalf("depth %d", n)
	}
	entries, err := r.ns.Client.XRange(ctx, r.keys.DeadLetter(), "-", "+").Result()
	if err != nil || len(entries) != 1 {
		t.Fatalf("%v %v", entries, err)
	}
	v := entries[0].Values
	if v["queue"] != "jobs:auth:refresh" || v["reason"] != "permanent_failure" || v["raw"] != got[0].Raw {
		t.Fatalf("%v", v)
	}
}

// If the copy fails (here: the dead-letter key holds another type) the message must stay pending
// instead of being acknowledged and lost.
func TestAFailedDeadLetterCopyLeavesTheMessagePending(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.ns.Client.Set(ctx, r.keys.DeadLetter(), "not a stream", 0).Err(); err != nil {
		t.Fatal(err)
	}
	_ = r.q.Publish(ctx, jobs.AuthRefresh, env(1))
	got, _ := r.q.Read(ctx, jobs.AuthRefresh, "w", 1)
	if err := r.q.DeadLetter(ctx, got[0], "x", 100); err == nil {
		t.Fatal("the failure was swallowed")
	}
	if n, _ := r.q.Depth(ctx, jobs.AuthRefresh); n != 1 {
		t.Fatalf("the message was lost: depth %d", n)
	}
	page, _ := r.q.Reclaim(ctx, jobs.AuthRefresh, "w2", 0, "0-0", 10)
	if len(page.Deliveries) != 1 {
		t.Fatalf("the message is not pending any more: %+v", page)
	}
}

func TestDelayedRetriesArePromotedOnlyWhenDueAndOnceEach(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	for i := 1; i <= 6; i++ {
		due := clock.Millis(1000 * i)
		if err := r.q.Delay(ctx, jobs.Notifications, env(i), due); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.q.PromoteDue(ctx, 999, 100); err != nil || n != 0 {
		t.Fatalf("promoted %d before anything was due (err %v)", n, err)
	}
	var wg sync.WaitGroup
	moved := make([]int, 4)
	for i := range moved {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := r.q.PromoteDue(ctx, 4000, 100)
			if err != nil {
				t.Error(err)
			}
			moved[i] = n
		}()
	}
	wg.Wait()
	total := 0
	for _, n := range moved {
		total += n
	}
	if depth, _ := r.q.Depth(ctx, jobs.Notifications); total != 4 || depth != 4 {
		t.Fatalf("promoted %v (total %d), stream depth %d, want 4 and 4", moved, total, depth)
	}
	if n, _ := r.q.PromoteDue(ctx, 1_000_000, 1); n != 1 {
		t.Fatalf("limit: promoted %d, want 1", n)
	}
	got, _ := r.q.Read(ctx, jobs.Notifications, "w", 20)
	var back job.Envelope
	if err := json.Unmarshal([]byte(got[0].Raw), &back); err != nil || back.JobID != uuid(1) {
		t.Fatalf("a promoted message must be the envelope itself: %+v %v", got[0], err)
	}
}

func TestTheEpochMarkerIsAbsentUntilMarkedAndMarkingTwiceChangesNothing(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if ok, err := r.q.Epoch(ctx); err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	if err := r.q.MarkEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.q.MarkEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.q.Epoch(ctx); !ok {
		t.Fatal("marker missing")
	}
	r.ns.Wipe(ctx)
	if ok, _ := r.q.Epoch(ctx); ok {
		t.Fatal("a wiped Redis still has its marker")
	}
}

func TestReadingAStreamWhoseGroupIsGoneReportsNoGroup(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.ns.Wipe(ctx)
	if _, err := r.q.Read(ctx, jobs.Notifications, "w", 1); !errors.Is(err, jobs.ErrNoGroup) {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.q.Reclaim(ctx, jobs.Notifications, "w", 0, "0-0", 1); !errors.Is(err, jobs.ErrNoGroup) {
		t.Fatalf("reclaim err = %v", err)
	}
}

func TestALeaseHasOneOwnerAndOnlyTheOwnerCanRenewOrReleaseIt(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	a, ok, err := r.lease.Acquire(ctx, "job:k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if _, ok, _ := r.lease.Acquire(ctx, "job:k", time.Minute); ok {
		t.Fatal("a held lease was acquired twice")
	}
	if ok, err := a.Renew(ctx, time.Minute); err != nil || !ok {
		t.Fatalf("renew %v %v", ok, err)
	}
	// The lease expires and a new owner takes it: the old holder must be unable to touch it.
	if err := r.ns.Client.Del(ctx, r.keys.Lease("job:k")).Err(); err != nil {
		t.Fatal(err)
	}
	b, ok, _ := r.lease.Acquire(ctx, "job:k", time.Minute)
	if !ok {
		t.Fatal("the freed lease could not be taken")
	}
	if ok, _ := a.Renew(ctx, time.Minute); ok {
		t.Fatal("the old holder renewed the new owner's lease")
	}
	if ok, _ := a.Release(ctx); ok {
		t.Fatal("the old holder released the new owner's lease")
	}
	if exists, _ := r.ns.Client.Exists(ctx, r.keys.Lease("job:k")).Result(); exists != 1 {
		t.Fatal("the new owner's lease was removed")
	}
	if ok, _ := b.Release(ctx); !ok {
		t.Fatal("the owner could not release")
	}
	if ok, _ := b.Release(ctx); ok {
		t.Fatal("a lease released twice")
	}
}

func TestNothingTalksToRedisFromInsideADatabaseTransaction(t *testing.T) {
	r := setup(t)
	ctx := txguard.Mark(context.Background())
	if err := r.q.Publish(ctx, jobs.Notifications, env(1)); !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("publish: %v", err)
	}
	if _, _, err := r.lease.Acquire(ctx, "x", time.Minute); !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("lease: %v", err)
	}
	if _, err := r.q.Depth(ctx, jobs.Notifications); !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("depth: %v", err)
	}
}

func TestTheCountsOfDeadLettersAndDelayedRetriesAreReadWithoutChangingThem(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if n, err := r.q.DeadLetters(ctx); err != nil || n != 0 {
		t.Fatalf("dead letters %d %v", n, err)
	}
	if n, err := r.q.Delayed(ctx); err != nil || n != 0 {
		t.Fatalf("delayed %d %v", n, err)
	}
	if err := r.q.Delay(ctx, jobs.Notifications, env(1), clock.Millis(5_000)); err != nil {
		t.Fatal(err)
	}
	if err := r.q.Publish(ctx, jobs.Notifications, env(2)); err != nil {
		t.Fatal(err)
	}
	ds, err := r.q.Read(ctx, jobs.Notifications, "w", 1)
	if err != nil || len(ds) != 1 {
		t.Fatalf("%v %v", ds, err)
	}
	if err := r.q.DeadLetter(ctx, ds[0], "permanent_failure", 100); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // reading twice changes nothing
		if n, _ := r.q.DeadLetters(ctx); n != 1 {
			t.Fatalf("dead letters %d", n)
		}
		if n, _ := r.q.Delayed(ctx); n != 1 {
			t.Fatalf("delayed %d", n)
		}
	}
}
