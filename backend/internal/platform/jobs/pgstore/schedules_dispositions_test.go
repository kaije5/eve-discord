package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Keys compare by bytes whatever the database collation: "B" sorts before "a" and the wildcard
// characters of LIKE are ordinary characters in a prefix.
func TestScheduleKeysSortByBytesAndAPrefixIsLiteral(t *testing.T) {
	e, s := schedules(t)
	ctx := context.Background()
	now := e.clk.Now()
	for _, k := range []string{"a", "B", "_x", "%x", "ax", "bx", "a%"} {
		if err := s.Upsert(ctx, spec(k, jobs.Notifications, time.Minute, now.Plus(-time.Second)), now); err != nil {
			t.Fatal(err)
		}
	}
	due, err := s.Due(ctx, now, 10, []jobs.Queue{jobs.Notifications})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range due {
		got = append(got, d.Key)
	}
	want := []string{"%x", "B", "_x", "a", "a%", "ax", "bx"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("equal due times must order by key bytes: got %v want %v", got, want)
		}
	}
	err = e.pool.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		for prefix, exp := range map[string]int{"%": 1, "_": 1, "a": 3, "a%": 1, "": 7} {
			keys, err := pgstore.ScheduleKeysWithPrefix(ctx, tx, prefix)
			if err != nil || len(keys) != exp {
				t.Fatalf("prefix %q: keys=%v err=%v want %d", prefix, keys, err, exp)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
