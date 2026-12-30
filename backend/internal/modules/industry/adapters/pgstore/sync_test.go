package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const syncNow = clock.Millis(1_800_000_000_000)

type guard struct {
	mu        sync.Mutex
	connected bool
	err       error
	asked     []string
}

func (g *guard) Connected(_ context.Context, _ id.Workspace, _ id.Character, feature string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, feature)
	return g.connected, g.err
}

type fakeIndustry struct {
	mu            sync.Mutex
	blueprints    application.Fetched[application.BlueprintObs]
	jobRows       application.Fetched[application.JobObs]
	bpErr, jobErr error
	sawToken      []string
}

func newFakeIndustry() *fakeIndustry {
	at, exp := syncNow-5_000, syncNow+3_600_000
	return &fakeIndustry{
		blueprints: application.Fetched[application.BlueprintObs]{Rows: []application.BlueprintObs{obsBlueprint(1, 5), obsBlueprint(2, 5)}, ObservedAt: &at, Expires: &exp},
		jobRows:    application.Fetched[application.JobObs]{Rows: []application.JobObs{obsJob(9)}, ObservedAt: &at},
	}
}

func (f *fakeIndustry) Blueprints(_ context.Context, _ id.Character, tok secret.Secret) (application.Fetched[application.BlueprintObs], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sawToken = append(f.sawToken, tok.Reveal())
	return f.blueprints, f.bpErr
}

func (f *fakeIndustry) Jobs(context.Context, id.Character, secret.Secret) (application.Fetched[application.JobObs], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobRows, f.jobErr
}

type fakeSkills struct {
	skills      application.Fetched[application.SkillObs]
	standings   application.Fetched[application.StandingObs]
	skErr, stEr error
}

func newFakeSkills() *fakeSkills {
	return &fakeSkills{
		skills:    application.Fetched[application.SkillObs]{Rows: []application.SkillObs{{ID: 3380, Level: 5}}},
		standings: application.Fetched[application.StandingObs]{Rows: []application.StandingObs{{FromID: 500_001, FromType: "faction", StandingMilli: 5000}}},
	}
}

func (f *fakeSkills) Skills(context.Context, id.Character, secret.Secret) (application.Fetched[application.SkillObs], error) {
	return f.skills, f.skErr
}

func (f *fakeSkills) Standings(context.Context, id.Character, secret.Secret) (application.Fetched[application.StandingObs], error) {
	return f.standings, f.stEr
}

type syncRig struct {
	*rig
	guard *guard
	clk   *clock.Manual
}

func newSyncRig(t *testing.T) *syncRig {
	t.Helper()
	r := newRig(t, nil, true)
	r.clk.Set(syncNow)
	return &syncRig{rig: r, guard: &guard{connected: true}, clk: r.clk}
}

func (s *syncRig) industry(api application.IndustryAPI) *application.IndustrySource {
	return application.NewIndustrySource(api, s.store, s.guard, s.clk)
}

func (s *syncRig) skills(api application.SkillsAPI) *application.SkillsSource {
	return application.NewSkillsSource(api, s.store, s.guard, s.clk)
}

func (s *syncRig) sync(src interface {
	Sync(context.Context, actor.Actor, id.Character, secret.Secret) (grantsync.Report, error)
}) error {
	_, err := src.Sync(bg, actors.For(s.t, wsA), me(), secret.New("tok"))
	return err
}

func category(t *testing.T, err error) fault.Category {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	return fault.CategoryOf(err)
}

func TestEachFeatureAsksForExactlyItsScopes(t *testing.T) {
	s := newSyncRig(t)
	ind, sk := s.industry(newFakeIndustry()), s.skills(newFakeSkills())
	if ind.Name() != "industry" || ind.Feature() != "industry" || sk.Name() != "industry_skills" || sk.Feature() != "industry_skills" {
		t.Fatalf("names: %q %q %q %q", ind.Name(), ind.Feature(), sk.Name(), sk.Feature())
	}
	if ind.Interval() != 30*time.Minute || sk.Interval() != 6*time.Hour {
		t.Fatalf("intervals: %v %v", ind.Interval(), sk.Interval())
	}
	if application.BlueprintsScope != "esi-characters.read_blueprints.v1" || application.JobsScope != "esi-industry.read_character_jobs.v1" ||
		application.SkillsScope != "esi-skills.read_skills.v1" || application.StandingsScope != "esi-characters.read_standings.v1" {
		t.Fatal("a scope changed")
	}
}

func TestASyncStoresBlueprintsAndJobsWithTheObservedTime(t *testing.T) {
	s := newSyncRig(t)
	if err := s.sync(s.industry(newFakeIndustry())); err != nil {
		t.Fatal(err)
	}
	w := workspace(wsA)
	if bps, _ := s.store.BlueprintsOf(bg, w, me()); len(bps) != 2 {
		t.Fatalf("%d blueprints", len(bps))
	}
	if jobs, _ := s.store.JobsOf(bg, w, me()); len(jobs) != 1 {
		t.Fatalf("%d jobs", len(jobs))
	}
	st, ok, err := s.store.ObservationState(bg, w, me(), application.ObsJobs)
	if err != nil || !ok || st.ObservedAt == nil || *st.ObservedAt != syncNow-5_000 || st.SyncedAt != syncNow {
		t.Fatalf("state = %+v %v %v", st, ok, err)
	}
	if len(s.guard.asked) != 1 || s.guard.asked[0] != "industry" {
		t.Fatalf("guard asked %v", s.guard.asked)
	}
}

func TestAFailedSecondCallStagesNothingAndKeepsTheOldRows(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeIndustry()
	src := s.industry(api)
	if err := s.sync(src); err != nil {
		t.Fatal(err)
	}
	api.blueprints.Rows = []application.BlueprintObs{obsBlueprint(3, 5)}
	api.jobErr = fault.New(fault.TransientInfra, "boom")
	if err := s.sync(src); category(t, err) != fault.TransientInfra {
		t.Fatalf("err = %v", err)
	}
	kept, _ := s.store.BlueprintsOf(bg, workspace(wsA), me())
	if len(kept) != 2 || kept[0].ItemID != 1 || kept[1].ItemID != 2 {
		t.Fatalf("kept = %+v", kept)
	}
}

func TestARefusedTokenIsPassedThroughAsAuthentication(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeIndustry()
	api.bpErr = fault.New(fault.Authentication, "ESI refused the token")
	if err := s.sync(s.industry(api)); category(t, err) != fault.Authentication {
		t.Fatalf("err = %v", err)
	}
}

func TestARemovedWorkspaceIsAPermanentErrorAndNothingIsRecreated(t *testing.T) {
	s := newSyncRig(t)
	s.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	err := s.sync(s.industry(newFakeIndustry()))
	if category(t, err) != fault.MissingData || fault.MissingData.RetryClass(0).Class != fault.ClassPermanent {
		t.Fatalf("err = %v", err)
	}
	if n := s.count(`SELECT COUNT(*) FROM industry_character_blueprints`); n != 0 {
		t.Fatalf("%d rows were recreated", n)
	}
}

func TestARevokedGrantStoresNothing(t *testing.T) {
	s := newSyncRig(t)
	src := s.industry(newFakeIndustry())
	if err := s.sync(src); err != nil {
		t.Fatal(err)
	}
	// The grant is revoked while ESI is being read: the purge ran before, so nothing may come back.
	if _, err := s.store.PurgeCharacterSources(bg, workspace(wsA), me(), []application.ObsSource{application.ObsBlueprints, application.ObsJobs}); err != nil {
		t.Fatal(err)
	}
	s.guard.connected = false
	if err := s.sync(src); category(t, err) != fault.Authorization {
		t.Fatalf("err = %v", err)
	}
	if bps, _ := s.store.BlueprintsOf(bg, workspace(wsA), me()); len(bps) != 0 {
		t.Fatal("a revoked grant brought its data back")
	}
	s.guard.err = errors.New("db down password=hunter2")
	err := s.sync(src)
	if category(t, err) != fault.TransientInfra || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("guard failure = %v", err)
	}
}

func TestTheSkillsSourceStoresSkillsAndStandings(t *testing.T) {
	s := newSyncRig(t)
	if err := s.sync(s.skills(newFakeSkills())); err != nil {
		t.Fatal(err)
	}
	w := workspace(wsA)
	sk, ok, err := s.store.SkillsOf(bg, w, me())
	if err != nil || !ok || len(sk) != 1 || sk[0].ID != 3380 || sk[0].Level != 5 {
		t.Fatalf("skills = %+v %v %v", sk, ok, err)
	}
	if st, _ := s.store.StandingsOf(bg, w, me()); len(st) != 1 {
		t.Fatalf("%d standings", len(st))
	}
	if len(s.guard.asked) != 1 || s.guard.asked[0] != "industry_skills" {
		t.Fatalf("guard asked %v", s.guard.asked)
	}
}

func TestPurgingOneFeatureKeepsTheOtherFeaturesData(t *testing.T) {
	s := newSyncRig(t)
	if err := s.sync(s.industry(newFakeIndustry())); err != nil {
		t.Fatal(err)
	}
	if err := s.sync(s.skills(newFakeSkills())); err != nil {
		t.Fatal(err)
	}
	w := workspace(wsA)
	eraser := application.NewEraser(s.store)
	if eraser.Name() != "industry" || eraser.Module() != "industry" {
		t.Fatalf("names %q %q", eraser.Name(), eraser.Module())
	}
	if err := eraser.Purge(bg, w, me(), []string{"industry"}); err != nil {
		t.Fatal(err)
	}
	if bps, _ := s.store.BlueprintsOf(bg, w, me()); len(bps) != 0 {
		t.Fatal("blueprints survived")
	}
	if jobs, _ := s.store.JobsOf(bg, w, me()); len(jobs) != 0 {
		t.Fatal("jobs survived")
	}
	if _, ok, _ := s.store.SkillsOf(bg, w, me()); !ok {
		t.Fatal("skills went with the industry feature")
	}
	// Another module's feature is none of its business.
	if err := eraser.Purge(bg, w, me(), []string{"colonies"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.SkillsOf(bg, w, me()); !ok {
		t.Fatal("an unrelated feature purged skills")
	}
	if err := eraser.Purge(bg, w, me(), []string{"industry_skills"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.store.SkillsOf(bg, w, me()); ok {
		t.Fatal("skills survived")
	}
}

func TestAFailedJobWriteKeepsTheOldBlueprintsToo(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeIndustry()
	src := s.industry(api)
	if err := s.sync(src); err != nil {
		t.Fatal(err)
	}
	api.blueprints.Rows = []application.BlueprintObs{obsBlueprint(3, 5)}
	// The same job twice breaks the table's key, so the second write fails.
	api.jobRows.Rows = []application.JobObs{obsJob(7), obsJob(7)}
	if err := s.sync(src); err == nil {
		t.Fatal("a duplicate job was stored")
	}
	w := workspace(wsA)
	if kept, _ := s.store.BlueprintsOf(bg, w, me()); len(kept) != 2 || kept[0].ItemID != 1 {
		t.Fatalf("blueprints = %+v", kept)
	}
	if jobs, _ := s.store.JobsOf(bg, w, me()); len(jobs) != 1 || jobs[0].JobID != 9 {
		t.Fatalf("jobs = %+v", jobs)
	}
}

func TestAFailedStandingsWriteKeepsTheOldSkillsToo(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeSkills()
	src := s.skills(api)
	if err := s.sync(src); err != nil {
		t.Fatal(err)
	}
	api.skills.Rows = []application.SkillObs{{ID: 3380, Level: 1}}
	standing := application.StandingObs{FromID: 500_002, FromType: "faction", StandingMilli: 1000}
	api.standings.Rows = []application.StandingObs{standing, standing}
	if err := s.sync(src); err == nil {
		t.Fatal("a duplicate standing was stored")
	}
	if sk, _, _ := s.store.SkillsOf(bg, workspace(wsA), me()); len(sk) != 1 || sk[0].Level != 5 {
		t.Fatalf("skills = %+v", sk)
	}
}

func TestAListWithUnreadableRowsIsRefusedAndTheOldDataStays(t *testing.T) {
	s := newSyncRig(t)
	w := workspace(wsA)
	skillsAPI := newFakeSkills()
	skills := s.skills(skillsAPI)
	if err := s.sync(skills); err != nil {
		t.Fatal(err)
	}
	skillsAPI.skills = application.Fetched[application.SkillObs]{SkippedInvalid: 1}
	if err := s.sync(skills); category(t, err) != fault.TransientInfra {
		t.Fatalf("err = %v", err)
	}
	if sk, _, _ := s.store.SkillsOf(bg, w, me()); len(sk) != 1 || sk[0].Level != 5 {
		t.Fatalf("skills = %+v", sk)
	}

	api := newFakeIndustry()
	industrySrc := s.industry(api)
	if err := s.sync(industrySrc); err != nil {
		t.Fatal(err)
	}
	api.blueprints = application.Fetched[application.BlueprintObs]{SkippedInvalid: 1}
	if err := s.sync(industrySrc); category(t, err) != fault.TransientInfra {
		t.Fatalf("bad blueprints: %v", err)
	}
	api.blueprints = newFakeIndustry().blueprints
	api.jobRows = application.Fetched[application.JobObs]{SkippedInvalid: 2}
	if err := s.sync(industrySrc); category(t, err) != fault.TransientInfra {
		t.Fatalf("bad jobs: %v", err)
	}
	if bps, _ := s.store.BlueprintsOf(bg, w, me()); len(bps) != 2 {
		t.Fatalf("%d blueprints", len(bps))
	}
}

func TestAStoreRefusalIsPermanentAndTheTokenNeverAppearsInAnError(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeIndustry()
	api.blueprints.Rows = []application.BlueprintObs{obsBlueprint(1, 11)}
	err := s.sync(s.industry(api))
	if category(t, err) != fault.PermanentInfra {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "tok") {
		t.Fatalf("the token is in the error: %v", err)
	}
}

// ---- reference data ----

func smallRecipe(blueprint id.Type) application.SDERecipe {
	return application.SDERecipe{BlueprintType: blueprint, ProductType: blueprint - 1, ProductPerRun: 1, TimeSeconds: 60,
		Materials: []industry.Material{{Type: 34, Base: 5}}}
}

type fakeRecipes struct {
	mu            sync.Mutex
	release, vers string
	ok            bool
	versionErr    error
	fetched       application.SDEBlueprints
	fetchErr      error
	fetches       int
}

func newFakeRecipes(release, version string, recipes ...application.SDERecipe) *fakeRecipes {
	return &fakeRecipes{release: release, vers: version, ok: true,
		fetched: application.SDEBlueprints{ReleaseID: release, TableVersion: version, Recipes: recipes}}
}

func (f *fakeRecipes) Version(context.Context) (string, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.release, f.vers, f.ok, f.versionErr
}

func (f *fakeRecipes) Fetch(context.Context) (application.SDEBlueprints, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	return f.fetched, f.fetchErr
}

type costFeed struct {
	systems  application.Fetched[application.CostIndex]
	prices   application.Fetched[application.Price]
	sysErr   error
	priceErr error
}

func newCostFeed() *costFeed {
	five, six := clock.Millis(5), clock.Millis(6)
	return &costFeed{
		systems: application.Fetched[application.CostIndex]{Rows: []application.CostIndex{{SystemID: 30_000_142, ManufacturingPPB: 35_700_000}}, ObservedAt: &five},
		prices:  application.Fetched[application.Price]{Rows: []application.Price{{Type: 34, Adjusted: ptr(uint64(525))}}, ObservedAt: &six},
	}
}

func (c *costFeed) Systems(context.Context) (application.Fetched[application.CostIndex], error) {
	return c.systems, c.sysErr
}

func (c *costFeed) Prices(context.Context) (application.Fetched[application.Price], error) {
	return c.prices, c.priceErr
}

func TestANewTableVersionIsDownloadedAndStored(t *testing.T) {
	r := newRig(t, nil, true)
	feed := newFakeRecipes("R1", "v1", smallRecipe(682))
	out, err := application.NewRecipeSync(feed, r.store, r.clk).RunOnce(bg)
	if err != nil || out.Kind != application.RecipesLoaded || out.Recipes != 1 {
		t.Fatalf("out = %+v %v", out, err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); !ok || feed.fetches != 1 {
		t.Fatalf("stored %v, fetches %d", ok, feed.fetches)
	}
}

func TestAnUnchangedVersionDownloadsNothingAndKeepsTheRecipesFresh(t *testing.T) {
	r := newRig(t, nil, true)
	r.clk.Set(1_000)
	feed := newFakeRecipes("R1", "v1", smallRecipe(682))
	sync := application.NewRecipeSync(feed, r.store, r.clk)
	if _, err := sync.RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(5 * 24 * time.Hour)
	out, err := sync.RunOnce(bg)
	if err != nil || out.Kind != application.RecipesUnchanged || feed.fetches != 1 {
		t.Fatalf("out = %+v %v, fetches %d", out, err, feed.fetches)
	}
	st, _, _ := r.store.SDEState(bg)
	if st.LoadedAt != 1_000 || st.CheckedAt != r.clk.Now() {
		t.Fatalf("state = %+v, now %d", st, r.clk.Now())
	}
}

func TestAReleaseWithoutBlueprintsKeepsTheSnapshotAndIsNoCheck(t *testing.T) {
	r := newRig(t, nil, true)
	r.clk.Set(1_000)
	feed := newFakeRecipes("R1", "v1", smallRecipe(682))
	sync := application.NewRecipeSync(feed, r.store, r.clk)
	if _, err := sync.RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(24 * time.Hour)
	feed.ok = false
	out, err := sync.RunOnce(bg)
	if err != nil || out.Kind != application.RecipesNotInRelease {
		t.Fatalf("out = %+v %v", out, err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); !ok {
		t.Fatal("the snapshot was dropped")
	}
	if st, _, _ := r.store.SDEState(bg); st.CheckedAt != 1_000 {
		t.Fatalf("checked at %d: a release without the table counted as a check", st.CheckedAt)
	}
}

func TestAnEmptyTableNeverWipesTheSnapshot(t *testing.T) {
	r := newRig(t, nil, true)
	feed := newFakeRecipes("R1", "v1", smallRecipe(682))
	sync := application.NewRecipeSync(feed, r.store, r.clk)
	if _, err := sync.RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	feed.release, feed.vers = "R2", "v2"
	feed.fetched = application.SDEBlueprints{ReleaseID: "R2", TableVersion: "v2"}
	if _, err := sync.RunOnce(bg); category(t, err) != fault.UpstreamProtocol {
		t.Fatalf("err = %v", err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); !ok {
		t.Fatal("an empty table wiped the snapshot")
	}
}

func TestAFailedDownloadKeepsTheSnapshotAndReportsTheError(t *testing.T) {
	r := newRig(t, nil, true)
	feed := newFakeRecipes("R1", "v1", smallRecipe(682))
	sync := application.NewRecipeSync(feed, r.store, r.clk)
	if _, err := sync.RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	feed.release, feed.vers = "R2", "v2"
	feed.fetchErr = fault.New(fault.TransientInfra, "down")
	if _, err := sync.RunOnce(bg); category(t, err) != fault.TransientInfra {
		t.Fatalf("err = %v", err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); !ok {
		t.Fatal("a failed download dropped the snapshot")
	}
	feed.fetchErr, feed.versionErr = nil, fault.New(fault.TransientInfra, "index down")
	if _, err := sync.RunOnce(bg); category(t, err) != fault.TransientInfra {
		t.Fatalf("version error = %v", err)
	}
}

func TestCostDataIsStoredFromBothLists(t *testing.T) {
	r := newRig(t, nil, true)
	out, err := application.NewCostRefresh(newCostFeed(), r.store, r.clk).RunOnce(bg)
	if err != nil || out.Systems != 1 || out.Prices != 1 {
		t.Fatalf("out = %+v %v", out, err)
	}
	if v, ok, _ := r.store.CostIndex(bg, 30_000_142); !ok || v != 35_700_000 {
		t.Fatalf("index = %d %v", v, ok)
	}
	st, _, _ := r.store.CostState(bg)
	if st.IndicesObservedAt == nil || *st.IndicesObservedAt != 5 || st.PricesObservedAt == nil || *st.PricesObservedAt != 6 {
		t.Fatalf("state = %+v", st)
	}
}

func TestOneFailedListReplacesNothing(t *testing.T) {
	r := newRig(t, nil, true)
	feed := newCostFeed()
	if _, err := application.NewCostRefresh(feed, r.store, r.clk).RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	feed.priceErr = fault.New(fault.TransientInfra, "down")
	feed.systems = application.Fetched[application.CostIndex]{Rows: []application.CostIndex{{SystemID: 1, ManufacturingPPB: 1}}}
	if _, err := application.NewCostRefresh(feed, r.store, r.clk).RunOnce(bg); err == nil {
		t.Fatal("a half read replaced the data")
	}
	if v, ok, _ := r.store.CostIndex(bg, 30_000_142); !ok || v != 35_700_000 {
		t.Fatalf("old index = %d %v", v, ok)
	}
	if _, ok, _ := r.store.CostIndex(bg, 1); ok {
		t.Fatal("the new list was stored")
	}
}

func TestAnEmptyListNeverWipesStoredCostData(t *testing.T) {
	r := newRig(t, nil, true)
	feed := newCostFeed()
	if _, err := application.NewCostRefresh(feed, r.store, r.clk).RunOnce(bg); err != nil {
		t.Fatal(err)
	}
	feed.systems = application.Fetched[application.CostIndex]{}
	if _, err := application.NewCostRefresh(feed, r.store, r.clk).RunOnce(bg); category(t, err) != fault.UpstreamProtocol {
		t.Fatalf("err = %v", err)
	}
	if v, ok, _ := r.store.CostIndex(bg, 30_000_142); !ok || v != 35_700_000 {
		t.Fatalf("index = %d %v", v, ok)
	}
}

// Mirrors the Rust source tests: each source waits for the slower of its two caches.
func TestTheReportsWaitForTheSlowerCache(t *testing.T) {
	s := newSyncRig(t)
	api := newFakeIndustry() // blueprints expire in an hour, the jobs name no expiry
	short := syncNow + 300_000
	api.jobRows.Expires = &short
	report, err := s.industry(api).Sync(bg, actors.For(s.t, wsA), me(), secret.New("tok"))
	if err != nil || report.NextEligibleIn != time.Hour {
		t.Fatalf("%v %v", report, err)
	}
}
