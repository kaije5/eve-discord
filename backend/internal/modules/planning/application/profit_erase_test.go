package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

type eraseStore struct {
	application.Store
	erased []id.Workspace
}

func (s *eraseStore) EraseWorkspace(_ context.Context, ws id.Workspace) (uint64, error) {
	s.erased = append(s.erased, ws)
	return 0, nil
}

type releaser struct {
	released []string
	err      error
}

func (r *releaser) Release(_ context.Context, holder string) error {
	r.released = append(r.released, holder)
	return r.err
}

// A deleted workspace leaves no market held for nobody: the finder's holder goes before its rows.
func TestDeletingAWorkspaceReleasesTheProfitFindersMarkets(t *testing.T) {
	ws := wsOf(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	store, rel := &eraseStore{}, &releaser{}
	e := application.NewEraser(store)
	e.ReleaseProfitHolds(rel)
	if _, err := e.EraseWorkspace(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if len(rel.released) != 1 || rel.released[0] != "planning:profit:"+ws.String() || len(store.erased) != 1 {
		t.Fatalf("released %v erased %v", rel.released, store.erased)
	}
}

func TestAFailedReleaseStopsTheDeletionSoItCanBeRepeated(t *testing.T) {
	ws := wsOf(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	store, rel := &eraseStore{}, &releaser{err: errors.New("market data is down")}
	e := application.NewEraser(store)
	e.ReleaseProfitHolds(rel)
	if _, err := e.EraseWorkspace(context.Background(), ws); !errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("a release that fails: %v", err)
	}
	if len(store.erased) != 0 {
		t.Fatal("the rows were removed while the markets were still held")
	}
}
