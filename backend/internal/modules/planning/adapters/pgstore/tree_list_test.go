package pgstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

func TestListShowsTheWorkspacesTreesNewestFirstAndNothingOfAnotherWorkspace(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	first, err := r.trees.Create(ctx, r.a, spec(true))
	if err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Minute)
	second, err := r.trees.Create(ctx, r.a, spec(false))
	if err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Minute)
	if _, err := r.trees.Cancel(ctx, r.a, first.ID, first.Version); err != nil {
		t.Fatal(err)
	}
	other, err := r.trees.Create(ctx, r.b, spec(false))
	if err != nil {
		t.Fatal(err)
	}

	got, err := r.trees.List(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != second.ID || got[1].ID != first.ID {
		t.Fatalf("newest first, only this workspace's: %+v", got)
	}
	if s := got[0]; s.State != application.TreeActive || s.Root != hull || s.Units != 2 || s.Goals != 1 || s.LocationID != home || s.Version != second.Version {
		t.Fatalf("the summary of an active tree with one goal (the root): %+v", s)
	}
	if s := got[1]; s.State != application.TreeCancelled || s.Goals != 2 || s.Version != first.Version+1 {
		t.Fatalf("a cancelled tree keeps its goal count and its raised version: %+v", s)
	}
	if got[0].CreatedAt <= got[1].CreatedAt || got[1].UpdatedAt <= got[1].CreatedAt {
		t.Fatalf("times: %+v", got)
	}
	for _, s := range got {
		if s.ID == other.ID {
			t.Fatal("another workspace's tree leaked")
		}
	}
	mine, err := r.trees.List(ctx, r.b)
	if err != nil || len(mine) != 1 || mine[0].ID != other.ID {
		t.Fatalf("the other workspace sees only its own tree: %v %+v", err, mine)
	}
}

func TestListIsBounded(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	total := application.MaxListedTrees + 5
	for i := 0; i < total; i++ {
		r.exec(`INSERT INTO planning_trees (tree_id, workspace_id, root_type_id, units, source_kind, source_character_id,
location_id, state, version, created_at, updated_at) VALUES ($1, $2, $3, 1, 'character', $4, $5, 'cancelled', 1, $6, $6)`,
			fmt.Sprintf("%032x", 100+i), wsA, int64(hull), int64(character), int64(home), int64(1_000+i))
	}
	got, err := r.trees.List(ctx, r.a)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != application.MaxListedTrees {
		t.Fatalf("listed %d, want the bound %d", len(got), application.MaxListedTrees)
	}
	if got[0].ID != fmt.Sprintf("%032x", 100+total-1) || got[len(got)-1].ID != fmt.Sprintf("%032x", 100+5) {
		t.Fatalf("the newest %d are kept: first %s last %s", application.MaxListedTrees, got[0].ID, got[len(got)-1].ID)
	}
}
