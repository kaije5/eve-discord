package pgstore_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
)

func TestRecoveryWorksInBoundedBatchesAndResumesAfterAnInterruption(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		id := enqueue(t, e, i, fmt.Sprintf("k%d", i), jobs.Notifications)
		if err := e.out.MarkPublished(ctx, id, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// Each run recovers at most its batch; a run that stops early (a crash) is simply run again.
	for _, want := range []int64{2, 2, 1, 0} {
		if n, err := e.out.RecoverUnfinished(ctx, 2); err != nil || n != want {
			t.Fatalf("recovered %d (err %v), want %d", n, err, want)
		}
	}
	if pending, _ := e.out.PendingCount(ctx); pending != 5 {
		t.Fatalf("pending %d, want all 5 rows back", pending)
	}
}

func TestRecoveryRacingAClaimantNeitherLosesNorDuplicatesRows(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	keys := []string{"a", "b", "c", "d"}
	for i, k := range keys {
		id := enqueue(t, e, i+1, k, jobs.Notifications)
		if err := e.out.MarkPublished(ctx, id, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	claimed := make(chan []string, 1)
	go func() {
		var seen []string
		for i := 0; i < 20; i++ {
			rows, err := e.out.Claim(ctx, e.clk.Now(), 10, []jobs.Queue{jobs.Notifications})
			if err != nil {
				t.Error(err)
			}
			for _, r := range rows {
				seen = append(seen, r.Envelope.IdempotencyKey)
			}
		}
		claimed <- seen
	}()
	var recovered int64
	for i := 0; i < 5; i++ {
		n, err := e.out.RecoverUnfinished(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		recovered += n
	}
	seen := <-claimed
	// Whatever the claimant missed while recovery ran is still claimable afterwards.
	rest, err := e.out.Claim(ctx, e.clk.Now().Plus(1<<30), 10, []jobs.Queue{jobs.Notifications})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rest {
		seen = append(seen, r.Envelope.IdempotencyKey)
	}
	slices.Sort(seen)
	if recovered != 4 || !slices.Equal(seen, keys) {
		t.Fatalf("recovered %d; delivered %v, want each of %v exactly once", recovered, seen, keys)
	}
}

// The database itself refuses an outbox status outside the three the code knows.
func TestTheDatabaseRefusesAnUnknownOutboxStatus(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := enqueue(t, e, 1, "k", jobs.Notifications)
	_, err := pgtest.Connect(t, e.db).Exec(ctx, `UPDATE outbox SET status = 'bogus' WHERE id = $1`, id)
	if pg.Code(err) != "23514" {
		t.Fatalf("code %q, want 23514 (check_violation): %v", pg.Code(err), err)
	}
}
