package pgstore_test

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func sorted(ts []id.Type) []id.Type {
	out := append([]id.Type(nil), ts...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (h *hubs) heldTypes(tree string) []id.Type {
	h.mu.Lock()
	defer h.mu.Unlock()
	return sorted(h.held[tree])
}

func (r *treeRig) twoHubs() application.HubSettings {
	s, err := r.trees.SetSettings(context.Background(), r.a, application.HubSettings{Hubs: []uint64{hubA, hubB}, ValuationHub: hubA})
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func TestATreeHoldsTheMarketsOfItsPartsAndReleasesThemWhenItEnds(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	r.twoHubs()
	v := rootOnly(t, r)
	want := []id.Type{mineral, shared, hull, component, rareBit}
	if got := r.hubs.heldTypes(v.ID); !reflect.DeepEqual(got, sorted(want)) {
		t.Fatalf("held %v, want %v", got, sorted(want))
	}
	if got := r.hubs.holdHub[v.ID]; !reflect.DeepEqual(got, []uint64{hubA, hubB}) {
		t.Fatalf("hubs: %v", got)
	}
	// Building the component brings in the part only it needs; buying it again takes it away.
	v = must(r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuild))
	if got := r.hubs.heldTypes(v.ID); !reflect.DeepEqual(got, sorted(append(want, extra))) {
		t.Fatalf("after building the component: %v", got)
	}
	v = must(r.trees.Flip(ctx, r.a, v.ID, v.Version, component, domain.ModeBuy))
	if got := r.hubs.heldTypes(v.ID); !reflect.DeepEqual(got, sorted(want)) {
		t.Fatalf("after buying it again: %v", got)
	}
	// Changing the hubs changes what is held.
	if _, err := r.trees.SetSettings(ctx, r.a, application.HubSettings{Hubs: []uint64{hubB}, ValuationHub: hubB}); err != nil {
		t.Fatal(err)
	}
	if got := r.hubs.holdHub[v.ID]; !reflect.DeepEqual(got, []uint64{hubB}) {
		t.Fatalf("new hubs: %v", got)
	}
	// Cancelling the tree releases its holder and cancels its goals.
	v = must(r.trees.Get(ctx, r.a, v.ID))
	if _, err := r.trees.Cancel(ctx, r.a, v.ID, v.Version); err != nil {
		t.Fatal(err)
	}
	if _, held := r.hubs.held[v.ID]; held {
		t.Fatal("a cancelled tree still holds markets")
	}
	if g := goalOf(t, must(r.svc.Overview(ctx, r.a)), hull); g.State != application.GoalCancelled {
		t.Fatalf("its goals are cancelled: %v", g.State)
	}
	if _, err := r.trees.Get(ctx, r.a, v.ID); err != nil {
		t.Fatalf("a cancelled tree can still be read: %v", err)
	}
	if _, err := r.trees.Flip(ctx, r.a, v.ID, v.Version+1, component, domain.ModeBuild); !isErr(err, application.ErrConflict) {
		t.Fatalf("a cancelled tree takes no change: %v", err)
	}
}

func TestStartRestoresTheHoldsALostRegistrationLeft(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	r.twoHubs()
	v := rootOnly(t, r)
	// The tree committed but its registration was lost, as when the process died in between.
	if err := r.hubs.ReleaseTree(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	n, err := r.trees.RestoreHolds(ctx)
	if err != nil || n != 1 {
		t.Fatalf("restored %d: %v", n, err)
	}
	if len(r.hubs.heldTypes(v.ID)) != 5 {
		t.Fatalf("held after restore: %v", r.hubs.heldTypes(v.ID))
	}
	// Repeating it changes nothing.
	if n, err := r.trees.RestoreHolds(ctx); err != nil || n != 1 {
		t.Fatalf("second restore %d: %v", n, err)
	}
}

func TestHubSettingsAreCheckedAndBelongToOneWorkspace(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	s, err := r.trees.Settings(ctx, r.a)
	if err != nil || len(s.Hubs) != 0 {
		t.Fatalf("no settings yet means no hubs, not a guess: %+v %v", s, err)
	}
	bad := []application.HubSettings{
		{},
		{Hubs: []uint64{hubA}, ValuationHub: hubB},
		{Hubs: []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9}, ValuationHub: 1},
		{Hubs: []uint64{hubA, hubA}, ValuationHub: hubA},
		{Hubs: []uint64{hubA}, ValuationHub: hubA, HaulingRate: ptr(-1)},
	}
	for i, b := range bad {
		if _, err := r.trees.SetSettings(ctx, r.a, b); !isInvalid(err) {
			t.Fatalf("case %d: %v", i, err)
		}
	}
	rate := int64(150)
	got, err := r.trees.SetSettings(ctx, r.a, application.HubSettings{Hubs: []uint64{hubA, hubB}, ValuationHub: hubB, HaulingRate: &rate})
	if err != nil || got.ValuationHub != hubB || got.HaulingRate == nil || *got.HaulingRate != 150 {
		t.Fatalf("%+v %v", got, err)
	}
	again, err := r.trees.SetSettings(ctx, r.a, application.HubSettings{Hubs: []uint64{hubA}, ValuationHub: hubA})
	if err != nil || len(again.Hubs) != 1 || again.HaulingRate != nil {
		t.Fatalf("a second save replaces the first: %+v %v", again, err)
	}
	if other, err := r.trees.Settings(ctx, r.b); err != nil || len(other.Hubs) != 0 {
		t.Fatalf("another workspace sees nothing: %+v %v", other, err)
	}
}

func ptr(v int64) *int64 { return &v }

func TestDeletingAWorkspaceReleasesItsTreesMarketHolds(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	r.twoHubs()
	a := rootOnly(t, r)
	r.a, r.b = r.b, r.a // the second workspace builds one too
	b := rootOnly(t, r)
	r.a, r.b = r.b, r.a

	eraser := application.NewEraser(r.store)
	eraser.ReleaseTreeHolds(r.store, r.hubs)
	if _, err := eraser.EraseWorkspace(ctx, r.a.Workspace()); err != nil {
		t.Fatal(err)
	}
	if _, held := r.hubs.held[a.ID]; held {
		t.Fatal("the deleted workspace's tree still holds markets, which would be collected for nobody")
	}
	if _, held := r.hubs.held[b.ID]; !held {
		t.Fatal("another workspace's holds must stay")
	}
	if n := r.count(`SELECT count(*) FROM planning_trees WHERE workspace_id = $1`, wsA); n != 0 {
		t.Fatalf("trees left: %d", n)
	}
	// Idempotent: a second erase finds nothing and releases nothing more.
	if _, err := eraser.EraseWorkspace(ctx, r.a.Workspace()); err != nil {
		t.Fatal(err)
	}
}
