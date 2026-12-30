package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

var syncChar = id.NewCharacter(90000001)

type fakeAPI struct {
	fetched application.Fetched
	err     error
	token   string
}

func (f *fakeAPI) CharacterAssets(_ context.Context, _ id.Character, token secret.Secret) (application.Fetched, error) {
	f.token = token.Reveal()
	return f.fetched, f.err
}

type fakeCategories struct {
	cats  map[id.Type]uint32
	err   error
	asked []id.Type
}

func (f *fakeCategories) Categories(_ context.Context, types []id.Type) (map[id.Type]uint32, error) {
	f.asked = append([]id.Type(nil), types...)
	return f.cats, f.err
}

type fakeSnapshots struct {
	commits  []application.SnapshotCommit
	err      error
	purged   []id.Character
	removed  []id.Character
	erased   uint64
	observed map[id.Character]clock.Millis
}

func (f *fakeSnapshots) Commit(_ context.Context, c application.SnapshotCommit) error {
	if f.err != nil {
		return f.err
	}
	f.commits = append(f.commits, c)
	return nil
}
func (f *fakeSnapshots) LatestObservation(_ context.Context, _ id.Workspace, ch id.Character) (clock.Millis, bool, error) {
	at, ok := f.observed[ch]
	return at, ok, f.err
}
func (f *fakeSnapshots) PurgeCharacter(_ context.Context, _ id.Workspace, ch id.Character) error {
	f.purged = append(f.purged, ch)
	return f.err
}
func (f *fakeSnapshots) RemoveCharacter(_ context.Context, _ id.Workspace, ch id.Character) error {
	f.removed = append(f.removed, ch)
	return f.err
}
func (f *fakeSnapshots) EraseWorkspace(context.Context, id.Workspace) (uint64, error) {
	return f.erased, f.err
}

func row(item uint64, typ id.Type, qty uint64, loc uint64, kind domain.LocationKind, flag string) domain.AssetRow {
	return domain.AssetRow{ItemID: item, TypeID: typ, Quantity: qty, LocationID: loc, LocationKind: kind, Flag: flag}
}

func newSource(api *fakeAPI, cats *fakeCategories, snaps *fakeSnapshots) *application.AssetsSource {
	return application.NewAssetsSource(api, cats, snaps, clock.NewManual(1_000_000))
}

func TestTheSourceNamesItselfForTheGrantsRunner(t *testing.T) {
	s := newSource(&fakeAPI{}, &fakeCategories{}, &fakeSnapshots{})
	if s.Name() != "assets" || s.Feature() != "assets" {
		t.Fatalf("name %q feature %q", s.Name(), s.Feature())
	}
	if application.AssetsScope != "esi-assets.read_assets.v1" {
		t.Fatalf("scope %q", application.AssetsScope)
	}
}

func TestSyncResolvesGroupsAndCommitsOneSnapshot(t *testing.T) {
	obs := clock.Millis(900_000)
	api := &fakeAPI{fetched: application.Fetched{
		Rows: []domain.AssetRow{
			row(1, trit, 100, jita, domain.LocationStation, "Hangar"),
			row(2, trit, 50, jita, domain.LocationStation, "Hangar"),
			row(3, pye, 7, jita, domain.LocationStation, "Hangar"),
		},
		ObservedAt: &obs, SkippedInvalid: 2,
	}}
	cats := &fakeCategories{cats: map[id.Type]uint32{trit: 4, pye: 4}}
	snaps := &fakeSnapshots{}
	a := actors.For(t, wsID)
	if _, err := newSource(api, cats, snaps).Sync(context.Background(), a, syncChar, secret.New("tok")); err != nil {
		t.Fatal(err)
	}
	if api.token != "tok" {
		t.Fatal("the access token did not reach the API")
	}
	if len(cats.asked) != 2 || cats.asked[0] != trit || cats.asked[1] != pye {
		t.Fatalf("categories are asked once for every distinct type, sorted: %v", cats.asked)
	}
	if len(snaps.commits) != 1 {
		t.Fatalf("commits: %d", len(snaps.commits))
	}
	c := snaps.commits[0]
	if c.Workspace != a.Workspace() || c.Character != syncChar || c.Now != 1_000_000 || c.SkippedInvalid != 2 || c.ObservedAt == nil || *c.ObservedAt != obs {
		t.Fatalf("commit: %+v", c)
	}
	if len(c.Groups) != 2 || c.Groups[0].TypeID != trit || c.Groups[0].Eligible != 150 || c.Groups[1].Eligible != 7 {
		t.Fatalf("groups: %+v", c.Groups)
	}
}

func TestAnEmptyAssetListStillPublishesAnEmptySnapshot(t *testing.T) {
	snaps := &fakeSnapshots{}
	if _, err := newSource(&fakeAPI{}, &fakeCategories{}, snaps).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t")); err != nil {
		t.Fatal(err)
	}
	if len(snaps.commits) != 1 || len(snaps.commits[0].Groups) != 0 {
		t.Fatalf("an empty syncChar still replaces the old snapshot: %+v", snaps.commits)
	}
}

func TestAnAPIFailureKeepsItsClassAndCommitsNothing(t *testing.T) {
	limited := fault.NewRateLimited(30_000_000_000, "slow down")
	snaps := &fakeSnapshots{}
	_, err := newSource(&fakeAPI{err: limited}, &fakeCategories{}, snaps).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if !errors.Is(err, limited) || fault.CategoryOf(err) != fault.RateLimited || len(snaps.commits) != 0 {
		t.Fatalf("err %v commits %d", err, len(snaps.commits))
	}
}

func TestACategoryOutageEndsTheRunTransientWithoutPublishing(t *testing.T) {
	api := &fakeAPI{fetched: application.Fetched{Rows: []domain.AssetRow{row(1, trit, 1, jita, domain.LocationStation, "Hangar")}}}
	snaps := &fakeSnapshots{}
	_, err := newSource(api, &fakeCategories{err: errors.New("db password=hunter2")}, snaps).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if fault.CategoryOf(err) != fault.TransientInfra || len(snaps.commits) != 0 {
		t.Fatalf("err %v commits %d", err, len(snaps.commits))
	}
	if msg := err.Error(); msg == "" || containsAny(msg, "hunter2", "password") {
		t.Fatalf("the failure text leaks its cause: %q", msg)
	}
}

func TestAStoreFailureIsTransientAndAGoneWorkspaceIsDropped(t *testing.T) {
	api := &fakeAPI{}
	_, err := newSource(api, &fakeCategories{}, &fakeSnapshots{err: errors.New("down")}).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("store failure: %v", err)
	}
	_, err = newSource(api, &fakeCategories{}, &fakeSnapshots{err: application.ErrWorkspaceGone}).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if err != nil {
		t.Fatalf("a workspace erased during the sync leaves nothing to do: %v", err)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
	}
	return false
}

func TestDeletionHooksFollowTheStore(t *testing.T) {
	snaps := &fakeSnapshots{erased: 7}
	e := application.NewEraser(snaps)
	ws := actors.Workspace(t, wsID)
	if e.Module() != "inventory" {
		t.Fatalf("module %q", e.Module())
	}
	n, err := e.EraseWorkspace(context.Background(), ws)
	if err != nil || n != 7 {
		t.Fatalf("erase: %d %v", n, err)
	}
	if err := e.CharacterRemoved(context.Background(), ws, syncChar); err != nil || len(snaps.removed) != 1 || len(snaps.purged) != 0 {
		t.Fatalf("a removed syncChar loses snapshots and reservations: %v %+v", err, snaps)
	}
	// A disconnect (feature purge) touches the snapshots only when the assets feature was on.
	if err := e.Purge(context.Background(), ws, syncChar, []string{"market"}); err != nil || len(snaps.purged) != 0 {
		t.Fatalf("another feature leaves assets alone: %v", err)
	}
	if err := e.Purge(context.Background(), ws, syncChar, []string{"assets"}); err != nil || len(snaps.purged) != 1 {
		t.Fatalf("assets purge: %v %+v", err, snaps.purged)
	}
	if e.Name() != "inventory" {
		t.Fatalf("purger name %q", e.Name())
	}
}

func TestDeletionHookFailuresAreTransientAndLeakNothing(t *testing.T) {
	snaps := &fakeSnapshots{err: errors.New("conn refused host=db.internal")}
	e := application.NewEraser(snaps)
	ws := actors.Workspace(t, wsID)
	_, err := e.EraseWorkspace(context.Background(), ws)
	if fault.CategoryOf(err) != fault.TransientInfra || containsAny(err.Error(), "db.internal") {
		t.Fatalf("erase: %v", err)
	}
	if err := e.CharacterRemoved(context.Background(), ws, syncChar); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("removed: %v", err)
	}
	if err := e.Purge(context.Background(), ws, syncChar, []string{"assets"}); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("purge: %v", err)
	}
}

func TestLatestObservationIsEsiTimeElseCommitTime(t *testing.T) {
	snaps := &fakeSnapshots{observed: map[id.Character]clock.Millis{syncChar: 900}}
	o := application.NewObservations(snaps)
	ws := actors.Workspace(t, wsID)
	at, ok, err := o.Latest(context.Background(), ws, syncChar)
	if err != nil || !ok || at != 900 {
		t.Fatalf("%v %v %v", at, ok, err)
	}
	if _, ok, _ := o.Latest(context.Background(), ws, id.NewCharacter(5)); ok {
		t.Fatal("a syncChar without a snapshot has no observation")
	}
	snaps.err = errors.New("down")
	if _, _, err := o.Latest(context.Background(), ws, syncChar); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("outage: %v", err)
	}
}

// Mirrors the Rust source test: the report carries ESI's cache expiry relative to the run.
func TestTheReportCarriesTheCacheExpiryAndNothingWhenESIGaveNone(t *testing.T) {
	exp := clock.Millis(1_000_000 + 1_800_000)
	api := &fakeAPI{fetched: application.Fetched{Expires: &exp}}
	report, err := newSource(api, &fakeCategories{}, &fakeSnapshots{}).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if err != nil || report.NextEligibleIn != 30*time.Minute {
		t.Fatalf("%v %v", report, err)
	}
	report, err = newSource(&fakeAPI{}, &fakeCategories{}, &fakeSnapshots{}).Sync(context.Background(), actors.For(t, wsID), syncChar, secret.New("t"))
	if err != nil || report.NextEligibleIn != 0 {
		t.Fatalf("no expiry given: %v %v", report, err)
	}
	if got := newSource(api, &fakeCategories{}, &fakeSnapshots{}).Interval(); got != time.Hour {
		t.Fatalf("interval %v", got)
	}
}
