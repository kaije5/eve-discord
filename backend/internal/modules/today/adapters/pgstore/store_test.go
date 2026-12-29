package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	wsA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func rig(t *testing.T) *pgstore.Store {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 24, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	conn := pgtest.Connect(t, db)
	for _, w := range []string{wsA, wsB} {
		if _, err := conn.Exec(context.Background(), `INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w); err != nil {
			t.Fatal(err)
		}
	}
	return pgstore.New(pool)
}

func TestPutReplacesListsAndDeletesPerWorkspace(t *testing.T) {
	s := rig(t)
	ctx := context.Background()
	a, b := actors.For(t, wsA), actors.For(t, wsB)
	for _, st := range []struct{ who, ev string }{{wsA, "e1"}, {wsA, "e2"}, {wsB, "other"}} {
		if err := s.Put(ctx, actors.For(t, st.who), "k", st.ev, 1, 200); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List(ctx, a)
	if err != nil || len(got) != 1 || got["k"] != "e2" {
		t.Fatalf("list = %v, %v", got, err)
	}
	n, err := s.Delete(ctx, b, []string{"k", "zz"})
	if err != nil || n != 1 {
		t.Fatalf("delete = %d, %v", n, err)
	}
	if got, _ := s.List(ctx, a); len(got) != 1 {
		t.Fatalf("workspace A lost a snooze: %v", got)
	}
	if n, err := s.Delete(ctx, a, nil); err != nil || n != 0 {
		t.Fatalf("empty delete = %d, %v", n, err)
	}
}

func TestErasingTheWorkspaceRemovesItsSnoozes(t *testing.T) {
	s := rig(t)
	ctx := context.Background()
	for _, w := range []string{wsA, wsB} {
		if err := s.Put(ctx, actors.For(t, w), "k", "e", 1, 200); err != nil {
			t.Fatal(err)
		}
	}
	e := application.NewEraser(s)
	if e.Module() != "today" {
		t.Fatalf("module = %q", e.Module())
	}
	n, err := e.EraseWorkspace(ctx, actors.Workspace(t, wsA))
	if err != nil || n != 1 {
		t.Fatalf("erase = %d, %v", n, err)
	}
	if got, _ := s.List(ctx, actors.For(t, wsA)); len(got) != 0 {
		t.Fatalf("A still has %v", got)
	}
	if got, _ := s.List(ctx, actors.For(t, wsB)); len(got) != 1 {
		t.Fatalf("B lost its snooze: %v", got)
	}
}

func TestTheLimitHoldsForConcurrentSnoozesOfDifferentKeys(t *testing.T) {
	s := rig(t)
	ctx := context.Background()
	a := actors.For(t, wsA)
	if err := s.Put(ctx, a, "k0", "e", 1, 2); err != nil {
		t.Fatal(err)
	}
	var ok, full atomic.Int32
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch err := s.Put(ctx, a, fmt.Sprintf("k%d", i), "e", 1, 2); {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, attention.ErrTooMany):
				full.Add(1)
			default:
				t.Errorf("put: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 1 || full.Load() != 7 {
		t.Fatalf("ok=%d full=%d", ok.Load(), full.Load())
	}
	if got, _ := s.List(ctx, a); len(got) != 2 {
		t.Fatalf("rows = %d", len(got))
	}
	// Replacing an existing key is not a new row, even at the limit.
	if err := s.Put(ctx, a, "k0", "e2", 2, 2); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
}
