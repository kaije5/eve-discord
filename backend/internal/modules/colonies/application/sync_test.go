package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

type fakeAPI struct {
	layouts []domain.Layout
	err     error
	token   string
	expires *clock.Millis
}

func (f *fakeAPI) CharacterColonies(_ context.Context, _ id.Character, token secret.Secret) (application.Fetched, error) {
	f.token = token.Reveal()
	return application.Fetched{Layouts: f.layouts, Expires: f.expires}, f.err
}

type fakeGuard struct {
	connected bool
	err       error
}

func (g fakeGuard) Connected(context.Context, id.Workspace, id.Character) (bool, error) {
	return g.connected, g.err
}

// commitStore records commits; every other method of the port is absent on purpose, so a sync
// that touched anything else would panic.
type commitStore struct {
	application.Store
	err     error
	commits []commit
}

type commit struct {
	ws         id.Workspace
	ch         id.Character
	layouts    []domain.Layout
	observedAt clock.Millis
	now        clock.Millis
}

func (s *commitStore) CommitLayouts(_ context.Context, w id.Workspace, ch id.Character, l []domain.Layout, observedAt, now clock.Millis) error {
	if s.err != nil {
		return s.err
	}
	s.commits = append(s.commits, commit{w, ch, l, observedAt, now})
	return nil
}

type syncRig struct {
	api   *fakeAPI
	store *commitStore
	guard fakeGuard
	clk   *clock.Manual
}

func (r *syncRig) sync(t *testing.T) error {
	t.Helper()
	src := application.NewSource(r.api, r.store, r.guard, r.clk)
	_, err := src.Sync(context.Background(), actors.For(t, ws.String()), id.NewCharacter(77), secret.New("access-token-canary"))
	return err
}

func newSyncRig() *syncRig {
	return &syncRig{api: &fakeAPI{}, store: &commitStore{}, guard: fakeGuard{connected: true}, clk: clock.NewManual(t0)}
}

func TestSourceNamesTheFeatureAndAsksForExactlyThePlanetsScope(t *testing.T) {
	s := application.NewSource(nil, nil, nil, nil)
	if s.Name() != "colonies" || s.Feature() != "colonies" || application.Feature != "colonies" {
		t.Fatalf("source %q feature %q", s.Name(), s.Feature())
	}
	if application.Scope != "esi-planets.manage_planets.v1" {
		t.Fatalf("scope %q", application.Scope)
	}
}

func TestASyncCommitsTheCompleteReadForTheActorsWorkspace(t *testing.T) {
	r := newSyncRig()
	r.api.layouts = []domain.Layout{{PlanetID: 1}, {PlanetID: 2}}
	if err := r.sync(t); err != nil {
		t.Fatal(err)
	}
	if len(r.store.commits) != 1 {
		t.Fatalf("commits: %d", len(r.store.commits))
	}
	c := r.store.commits[0]
	if c.ws != ws || c.ch != id.NewCharacter(77) || len(c.layouts) != 2 || c.observedAt != t0 {
		t.Fatalf("commit %+v", c)
	}
	if r.api.token != "access-token-canary" {
		t.Fatal("the reader did not get the access token")
	}
}

func TestAFailedReadCommitsNothingAndKeepsTheErrorsCategory(t *testing.T) {
	r := newSyncRig()
	r.api.err = fault.New(fault.UpstreamProtocol, "one layout failed")
	err := r.sync(t)
	if err == nil || fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("error %v category %v", err, fault.CategoryOf(err))
	}
	if len(r.store.commits) != 0 {
		t.Fatal("a failed read replaced the previous layouts")
	}
}

func TestAnEmptyCompleteReadIsCommittedToClearTheColonies(t *testing.T) {
	r := newSyncRig()
	r.api.layouts = []domain.Layout{}
	if err := r.sync(t); err != nil {
		t.Fatal(err)
	}
	if len(r.store.commits) != 1 || len(r.store.commits[0].layouts) != 0 {
		t.Fatalf("commits %+v", r.store.commits)
	}
}

func TestACharacterThatIsNoLongerConnectedCommitsNothing(t *testing.T) {
	r := newSyncRig()
	r.guard = fakeGuard{connected: false}
	err := r.sync(t)
	if fault.CategoryOf(err) != fault.Authorization {
		t.Fatalf("error %v", err)
	}
	if len(r.store.commits) != 0 {
		t.Fatal("a revoked grant still committed")
	}
}

func TestAGrantCheckThatFailsIsRetryableAndCommitsNothing(t *testing.T) {
	r := newSyncRig()
	r.guard = fakeGuard{err: errors.New("db down")}
	err := r.sync(t)
	if fault.CategoryOf(err) != fault.TransientInfra || len(r.store.commits) != 0 {
		t.Fatalf("error %v, commits %d", err, len(r.store.commits))
	}
}

func TestAMissingWorkspaceIsMissingDataAndAStorageFailureIsTransient(t *testing.T) {
	r := newSyncRig()
	r.store.err = colonies.ErrNotFound
	if got := fault.CategoryOf(r.sync(t)); got != fault.MissingData {
		t.Fatalf("missing workspace: %v", got)
	}
	r.store.err = errors.New("connection reset")
	if got := fault.CategoryOf(r.sync(t)); got != fault.TransientInfra {
		t.Fatalf("storage failure: %v", got)
	}
}

// Mirrors the Rust source test: the report carries the colony list's cache expiry.
func TestTheReportCarriesTheCacheExpiry(t *testing.T) {
	r := newSyncRig()
	exp := r.clk.Now().Plus(10 * time.Minute)
	r.api.expires = &exp
	src := application.NewSource(r.api, r.store, r.guard, r.clk)
	report, err := src.Sync(context.Background(), actors.For(t, ws.String()), id.NewCharacter(77), secret.New("t"))
	if err != nil || report.NextEligibleIn != 10*time.Minute {
		t.Fatalf("%v %v", report, err)
	}
}
