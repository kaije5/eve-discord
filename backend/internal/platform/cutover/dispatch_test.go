package cutover_test

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// The tool's event types are the L02 job registry plus the scheduler's own event: a new job type
// must be classified on purpose, so a registry change fails here first.
func TestEveryJobTypeOfTheRegistryHasARule(t *testing.T) {
	raw, err := os.ReadFile("../../../../contracts/messages/registry.json")
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Jobs []struct {
			JobType string `json:"job_type"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	want := []string{"ScheduledJobDue"}
	for _, j := range reg.Jobs {
		want = append(want, j.JobType)
	}
	sort.Strings(want)
	got := cutover.JobTypes()
	if len(got) != len(want) {
		t.Fatalf("rules for %v, registry has %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("rules for %v, registry has %v", got, want)
		}
	}
}

func openPool(t *testing.T, e *env) *pg.Pool {
	t.Helper()
	p, err := pg.Open(context.Background(), pg.Config{URL: secret.New(e.db.URL), MaxConns: 2, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// What the Go dispatcher itself can find after the reset: nothing to claim, nothing to recover,
// nothing pending. The control copy proves the same calls do find the legacy rows before it.
func TestTheGoDispatcherFindsNoLegacyWorkAfterTheReset(t *testing.T) {
	ctx := context.Background()
	far := clock.Millis(seedClock + 10*60*1000)

	control := newEnv(t)
	seedSynthetic(t, control.db)
	cp := openPool(t, control)
	ob := jobstore.NewOutbox(cp)
	if n, err := ob.PendingCount(ctx); err != nil || n == 0 {
		t.Fatalf("control: pending %d, err %v", n, err)
	}
	if rows, err := ob.Claim(ctx, far, 100, jobs.AllQueues); err != nil || len(rows) == 0 {
		t.Fatalf("control: claimed %d, err %v", len(rows), err)
	}
	if n, err := ob.RecoverUnfinished(ctx, 100); err != nil || n == 0 {
		t.Fatalf("control: recovered %d, err %v", n, err)
	}
	cp.Close()

	e := newEnv(t)
	seedSynthetic(t, e.db)
	mustRun(t, e, apply)
	p := openPool(t, e)
	ob = jobstore.NewOutbox(p)
	if n, err := ob.PendingCount(ctx); err != nil || n != 0 {
		t.Fatalf("pending after the reset: %d, err %v", n, err)
	}
	if rows, err := ob.Claim(ctx, far, 100, jobs.AllQueues); err != nil || len(rows) != 0 {
		t.Fatalf("claimed %d legacy row(s) after the reset, err %v", len(rows), err)
	}
	if n, err := ob.RecoverUnfinished(ctx, 100); err != nil || n != 0 {
		t.Fatalf("recovery republished %d legacy row(s), err %v", n, err)
	}
}
