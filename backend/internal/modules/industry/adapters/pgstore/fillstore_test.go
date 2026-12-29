package pgstore_test

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

const now = clock.Millis(1_000_000)

func ch(n uint64) id.Character { return id.NewCharacter(n) }

func asInvalid(err error, target **industry.InvalidError) bool { return errors.As(err, target) }

func sdeRecipe(blueprint id.Type) application.SDERecipe {
	return application.SDERecipe{
		BlueprintType: blueprint, ProductType: blueprint - 1, ProductPerRun: 2, TimeSeconds: 600,
		// The SDE can list a material twice: the quantities add up.
		Materials: []industry.Material{{Type: 34, Base: 80}, {Type: 35, Base: 10}, {Type: 34, Base: 6}},
	}
}

func obsBlueprint(item uint64, me uint8) application.BlueprintObs {
	return application.BlueprintObs{ItemID: item, Type: 682, LocationID: home, LocationFlag: "Hangar", Quantity: -1, Runs: -1, ME: me, TE: 4}
}

func obsJob(n uint64) application.JobObs {
	p := id.Type(681)
	return application.JobObs{JobID: n, ActivityID: 1, BlueprintItemID: 1, BlueprintType: 682, ProductType: &p,
		Runs: 3, FacilityID: home, Status: "active", Start: 10, End: 20}
}

func profile(name string) industry.FacilityProfile {
	return industry.FacilityProfile{Name: name, SystemID: 30_000_142, FacilityTaxBP: 250, JobCostBonusBP: 300,
		SurchargeBP: 400, MaterialModifiersBP: []uint32{100, 420}, TimeModifiersBP: []uint32{1500}}
}

func observed[T any](at *clock.Millis, rows ...T) application.Observed[T] {
	return application.Observed[T]{ObservedAt: at, Rows: rows}
}

func TestRecipesAreReplacedWholeAndAnUnchangedVersionIsSkipped(t *testing.T) {
	r := newRig(t, nil, true)
	if _, ok, err := r.store.SDEState(bg); err != nil || ok {
		t.Fatalf("empty state = %v, %v", ok, err)
	}
	replaced, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", []application.SDERecipe{sdeRecipe(682), sdeRecipe(684)}, now)
	if err != nil || !replaced {
		t.Fatalf("first load = %v, %v", replaced, err)
	}
	got, release, ok, err := r.store.SDERecipe(bg, 682)
	if err != nil || !ok || release != "R1" {
		t.Fatalf("recipe = %+v %q %v %v", got, release, ok, err)
	}
	if got.ProductPerRun != 2 || got.TimeSeconds != 600 {
		t.Fatalf("header = %+v", got)
	}
	want := []industry.Material{{Type: 34, Base: 86}, {Type: 35, Base: 10}}
	if !reflect.DeepEqual(got.Materials, want) {
		t.Fatalf("materials = %+v, want %+v", got.Materials, want)
	}
	// The same table version is not loaded again.
	if replaced, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", []application.SDERecipe{sdeRecipe(686)}, now); err != nil || replaced {
		t.Fatalf("same version = %v, %v", replaced, err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 686); ok {
		t.Fatal("an unchanged version was loaded")
	}
	// A new version replaces everything.
	if replaced, err := r.store.ReplaceSDERecipes(bg, "R2", "v2", []application.SDERecipe{sdeRecipe(686)}, now); err != nil || !replaced {
		t.Fatalf("new version = %v, %v", replaced, err)
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); ok {
		t.Fatal("an old recipe survived a new version")
	}
	state, ok, err := r.store.SDEState(bg)
	if err != nil || !ok || state.ReleaseID != "R2" || state.TableVersion != "v2" {
		t.Fatalf("state = %+v %v %v", state, ok, err)
	}
}

func TestCostDataKeepsAnUnknownPriceUnknown(t *testing.T) {
	r := newRig(t, nil, true)
	indices := []application.CostIndex{{SystemID: 30_000_142, ManufacturingPPB: 35_700_000}}
	prices := []application.Price{{Type: 34, Adjusted: ptr(uint64(525))}, {Type: 35}, {Type: 36, Adjusted: ptr(uint64(0))}}
	if err := r.store.ReplaceCostData(bg, indices, prices, ptr(clock.Millis(5)), ptr(clock.Millis(6)), now); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := r.store.CostIndex(bg, 30_000_142); err != nil || !ok || v != 35_700_000 {
		t.Fatalf("index = %d %v %v", v, ok, err)
	}
	if _, ok, _ := r.store.CostIndex(bg, 30_000_999); ok {
		t.Fatal("an unknown system has an index")
	}
	got, err := r.store.AdjustedPrices(bg, []id.Type{34, 35, 36, 37})
	if err != nil {
		t.Fatal(err)
	}
	// A type ESI never listed is absent; an unpriced one is nil; a zero price is zero.
	if len(got) != 3 || got[34] == nil || *got[34] != 525 || got[35] != nil || got[36] == nil || *got[36] != 0 {
		t.Fatalf("prices = %v", got)
	}
	if _, listed := got[37]; listed {
		t.Fatal("an unlisted type is present")
	}
	if err := r.store.ReplaceCostData(bg, nil, nil, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := r.store.CostIndex(bg, 30_000_142); ok {
		t.Fatal("a second load did not replace the first")
	}
	state, ok, err := r.store.CostState(bg)
	if err != nil || !ok || state.IndicesObservedAt != nil || state.LoadedAt != now {
		t.Fatalf("state = %+v %v %v", state, ok, err)
	}
}

func TestObservationsAreReplacedWholePerCharacter(t *testing.T) {
	r := newRig(t, nil, true)
	w, a, b := workspace(wsA), ch(character), ch(character+1)
	steps := []struct {
		c    id.Character
		at   *clock.Millis
		rows []application.BlueprintObs
	}{
		{a, ptr(clock.Millis(7)), []application.BlueprintObs{obsBlueprint(1, 10), obsBlueprint(2, 0)}},
		{b, nil, []application.BlueprintObs{obsBlueprint(1, 3)}},
		{a, ptr(clock.Millis(8)), []application.BlueprintObs{obsBlueprint(2, 5)}},
	}
	for _, s := range steps {
		if err := r.store.ReplaceBlueprints(bg, w, s.c, now, observed(s.at, s.rows...)); err != nil {
			t.Fatal(err)
		}
	}
	mine, err := r.store.BlueprintsOf(bg, w, a)
	if err != nil || len(mine) != 1 || mine[0].ItemID != 2 || mine[0].ME != 5 {
		t.Fatalf("mine = %+v %v", mine, err)
	}
	if theirs, _ := r.store.BlueprintsOf(bg, w, b); len(theirs) != 1 {
		t.Fatalf("the other character has %d rows", len(theirs))
	}
	st, ok, err := r.store.ObservationState(bg, w, a, application.ObsBlueprints)
	if err != nil || !ok || st.ObservedAt == nil || *st.ObservedAt != 8 || st.Rows != 1 {
		t.Fatalf("state = %+v %v %v", st, ok, err)
	}
	if other, _ := r.store.BlueprintsOf(bg, workspace(wsB), a); len(other) != 0 {
		t.Fatal("another workspace sees the rows")
	}
}

func TestABadRowKeepsThePreviousSet(t *testing.T) {
	r := newRig(t, nil, true)
	w, a := workspace(wsA), ch(character)
	if err := r.store.ReplaceBlueprints(bg, w, a, now, observed(nil, obsBlueprint(1, 10))); err != nil {
		t.Fatal(err)
	}
	// ME 11 does not exist: the whole replacement is refused.
	err := r.store.ReplaceBlueprints(bg, w, a, now, observed(nil, obsBlueprint(2, 1), obsBlueprint(3, 11)))
	var inv *industry.InvalidError
	if !asInvalid(err, &inv) {
		t.Fatalf("err = %v, want invalid", err)
	}
	kept, _ := r.store.BlueprintsOf(bg, w, a)
	if len(kept) != 1 || kept[0].ItemID != 1 {
		t.Fatalf("kept = %+v", kept)
	}
}

func TestTooManyRowsAreRefusedWithoutTouchingOldOnes(t *testing.T) {
	r := newRig(t, nil, true)
	w, a := workspace(wsA), ch(character)
	if err := r.store.ReplaceJobs(bg, w, a, now, observed(nil, obsJob(1))); err != nil {
		t.Fatal(err)
	}
	many := make([]application.JobObs, 0, application.MaxJobs+1)
	for i := uint64(0); i <= application.MaxJobs; i++ {
		many = append(many, obsJob(i))
	}
	var inv *industry.InvalidError
	if err := r.store.ReplaceJobs(bg, w, a, now, observed(nil, many...)); !asInvalid(err, &inv) {
		t.Fatalf("err = %v, want invalid", err)
	}
	if jobs, _ := r.store.JobsOf(bg, w, a); len(jobs) != 1 {
		t.Fatalf("%d jobs kept", len(jobs))
	}
}

func TestIndustryListsAreReplacedInOneTransaction(t *testing.T) {
	r := newRig(t, nil, true)
	w, a := workspace(wsA), ch(character)
	if err := r.store.ReplaceIndustry(bg, w, a, now, observed(nil, obsBlueprint(1, 1)), observed(nil, obsJob(1))); err != nil {
		t.Fatal(err)
	}
	// The jobs list is refused, so the blueprints list must not change either.
	bad := obsJob(2)
	bad.Runs = 1 << 62
	err := r.store.ReplaceIndustry(bg, w, a, now, observed(nil, obsBlueprint(5, 1)), observed(nil, bad))
	var inv *industry.InvalidError
	if !asInvalid(err, &inv) {
		t.Fatalf("err = %v, want invalid", err)
	}
	bps, _ := r.store.BlueprintsOf(bg, w, a)
	if len(bps) != 1 || bps[0].ItemID != 1 {
		t.Fatalf("blueprints = %+v", bps)
	}
}

func TestSkillsAndStandingsRoundTripAndPurgeIsPerCharacter(t *testing.T) {
	r := newRig(t, nil, true)
	w, a, b := workspace(wsA), ch(character), ch(character+1)
	for _, c := range []id.Character{a, b} {
		skills := observed(nil, application.SkillObs{ID: 3380, Level: 5}, application.SkillObs{ID: 3388, Level: 4})
		standings := observed(nil, application.StandingObs{FromID: 500_001, FromType: "faction", StandingMilli: -1500})
		if err := r.store.ReplaceSkillsAndStandings(bg, w, c, now, skills, standings); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ReplaceIndustry(bg, w, c, now, observed(nil, obsBlueprint(1, 1)), observed(nil, obsJob(9))); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.SaveProfile(bg, w, profile("Home")); err != nil {
		t.Fatal(err)
	}
	skills, ok, err := r.store.SkillsOf(bg, w, a)
	if err != nil || !ok || !reflect.DeepEqual(skills, []application.SkillObs{{ID: 3380, Level: 5}, {ID: 3388, Level: 4}}) {
		t.Fatalf("skills = %+v %v %v", skills, ok, err)
	}
	if _, ok, _ := r.store.SkillsOf(bg, w, ch(1)); ok {
		t.Fatal("skills of a character never synced")
	}
	if st, _ := r.store.StandingsOf(bg, w, a); len(st) != 1 || st[0].StandingMilli != -1500 {
		t.Fatalf("standings = %+v", st)
	}

	all := []application.ObsSource{application.ObsBlueprints, application.ObsJobs, application.ObsSkills, application.ObsStandings}
	if n, err := r.store.PurgeCharacterSources(bg, w, a, all); err != nil || n != 5 {
		t.Fatalf("purged %d, %v", n, err)
	}
	if _, ok, _ := r.store.SkillsOf(bg, w, a); ok {
		t.Fatal("skills survived the purge")
	}
	if bps, _ := r.store.BlueprintsOf(bg, w, a); len(bps) != 0 {
		t.Fatal("blueprints survived the purge")
	}
	if jobs, _ := r.store.JobsOf(bg, w, a); len(jobs) != 0 {
		t.Fatal("jobs survived the purge")
	}
	if _, ok, _ := r.store.ObservationState(bg, w, a, application.ObsSkills); ok {
		t.Fatal("observation state survived the purge")
	}
	if _, ok, _ := r.store.SkillsOf(bg, w, b); !ok {
		t.Fatal("the other character lost its skills")
	}
	if ps, _ := r.store.Profiles(bg, w); len(ps) != 1 {
		t.Fatal("a purge removed a profile")
	}
}

func TestPurgeOfOneFeatureLeavesTheOther(t *testing.T) {
	r := newRig(t, nil, true)
	w, a := workspace(wsA), ch(character)
	if err := r.store.ReplaceSkills(bg, w, a, now, observed(nil, application.SkillObs{ID: 3380, Level: 1})); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ReplaceBlueprints(bg, w, a, now, observed(nil, obsBlueprint(1, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.PurgeCharacterSources(bg, w, a, []application.ObsSource{application.ObsBlueprints}); err != nil {
		t.Fatal(err)
	}
	if bps, _ := r.store.BlueprintsOf(bg, w, a); len(bps) != 0 {
		t.Fatal("blueprints survived")
	}
	if _, ok, _ := r.store.SkillsOf(bg, w, a); !ok {
		t.Fatal("skills were purged with blueprints")
	}
}

func TestProfilesAreValidatedAndUpdatedByName(t *testing.T) {
	r := newRig(t, nil, true)
	w := workspace(wsA)
	if err := r.store.SaveProfile(bg, w, profile("Home")); err != nil {
		t.Fatal(err)
	}
	changed := profile("Home")
	changed.FacilityTaxBP = 100
	if err := r.store.SaveProfile(bg, w, changed); err != nil {
		t.Fatal(err)
	}
	all, err := r.store.Profiles(bg, w)
	if err != nil || !reflect.DeepEqual(all, []industry.FacilityProfile{changed}) {
		t.Fatalf("profiles = %+v %v", all, err)
	}
	if _, ok, err := r.store.Profile(bg, w, "Nowhere"); ok || err != nil {
		t.Fatalf("missing profile = %v %v", ok, err)
	}
	got, ok, err := r.store.Profile(bg, w, "Home")
	if err != nil || !ok || !reflect.DeepEqual(got, changed) {
		t.Fatalf("profile = %+v %v %v", got, ok, err)
	}

	var inv *industry.InvalidError
	if err := r.store.SaveProfile(bg, w, industry.FacilityProfile{}); !asInvalid(err, &inv) {
		t.Fatalf("empty name err = %v", err)
	}
	for i := 0; i < 19; i++ {
		if err := r.store.SaveProfile(bg, w, profile(fmt.Sprintf("P%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	// 20 profiles is the limit; the 21st is refused, an existing one can still change.
	if err := r.store.SaveProfile(bg, w, profile("one too many")); !asInvalid(err, &inv) {
		t.Fatalf("21st profile err = %v", err)
	}
	if err := r.store.SaveProfile(bg, w, profile("P3")); err != nil {
		t.Fatal(err)
	}
}

func TestDeletingAWorkspaceRemovesObservationsAndKeepsSharedData(t *testing.T) {
	r := newRig(t, nil, true)
	w, a := workspace(wsA), ch(character)
	if _, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", []application.SDERecipe{sdeRecipe(682)}, now); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ReplaceIndustry(bg, w, a, now, observed(nil, obsBlueprint(1, 1)), observed(nil, obsJob(1))); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ReplaceSkills(bg, w, a, now, observed(nil, application.SkillObs{ID: 3380, Level: 1})); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SaveProfile(bg, w, profile("Home")); err != nil {
		t.Fatal(err)
	}
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for _, table := range []string{"industry_character_blueprints", "industry_character_jobs", "industry_character_skills",
		"industry_observation_state", "industry_facility_profiles"} {
		if n := r.count(`SELECT COUNT(*) FROM ` + table); n != 0 {
			t.Fatalf("%s kept %d rows", table, n)
		}
	}
	if _, _, ok, _ := r.store.SDERecipe(bg, 682); !ok {
		t.Fatal("shared recipes were deleted with a workspace")
	}
}

func TestARecipeAndItsReleaseAlwaysComeFromOneLoad(t *testing.T) {
	r := newRig(t, nil, true)
	load := func(n uint64) {
		rec := sdeRecipe(682)
		rec.TimeSeconds = n
		rec.Materials = []industry.Material{{Type: 34, Base: n}}
		if _, err := r.store.ReplaceSDERecipes(bg, fmt.Sprintf("R%d", n), fmt.Sprintf("v%d", n), []application.SDERecipe{rec}, now); err != nil {
			t.Error(err)
		}
	}
	load(1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := uint64(2); n < 40; n++ {
			load(n)
		}
	}()
	for i := 0; i < 200; i++ {
		rec, release, ok, err := r.store.SDERecipe(bg, 682)
		if err != nil || !ok {
			t.Fatalf("read = %v %v", ok, err)
		}
		// Header, materials and release name the same load.
		if release != fmt.Sprintf("R%d", rec.TimeSeconds) {
			t.Fatalf("release %q with time %d", release, rec.TimeSeconds)
		}
		if len(rec.Materials) != 1 || rec.Materials[0].Base != rec.TimeSeconds {
			t.Fatalf("materials %+v with time %d", rec.Materials, rec.TimeSeconds)
		}
	}
	wg.Wait()
}

func TestACheckMovesTheCheckedTimeButNotTheLoadTime(t *testing.T) {
	r := newRig(t, nil, true)
	if _, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", []application.SDERecipe{sdeRecipe(682)}, 100); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		v string
		t clock.Millis
	}{{"v1", 900}, {"v0", 5_000}, {"v1", 500}} {
		if err := r.store.ConfirmSDEVersion(bg, c.v, c.t); err != nil {
			t.Fatal(err)
		}
	}
	// A check of some other version changes nothing, and time never goes back.
	st, _, err := r.store.SDEState(bg)
	if err != nil || st.LoadedAt != 100 || st.CheckedAt != 900 {
		t.Fatalf("state = %+v %v", st, err)
	}
}

func TestClaimsGoToOnePlanAndComeBack(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	w, a := workspace(wsA), ch(character)
	bp := mustBlueprint(t, r, wsA, original())
	first := mustPlan(t, r, wsA, bp.ID, 1)
	bp2 := mustBlueprint(t, r, wsA, original())
	second := mustPlan(t, r, wsA, bp2.ID, 1)

	if ok, err := r.store.ClaimJob(bg, w, a, 77, first.ID); err != nil || !ok {
		t.Fatalf("first claim = %v %v", ok, err)
	}
	// The same plan asking again keeps it; another plan does not get it.
	if ok, err := r.store.ClaimJob(bg, w, a, 77, first.ID); err != nil || !ok {
		t.Fatalf("repeat claim = %v %v", ok, err)
	}
	if ok, err := r.store.ClaimJob(bg, w, a, 77, second.ID); err != nil || ok {
		t.Fatalf("second plan claim = %v %v", ok, err)
	}
	claimed, err := r.store.ClaimedJobs(bg, w, a)
	if err != nil || !reflect.DeepEqual(claimed, map[uint64]string{77: first.ID}) {
		t.Fatalf("claimed = %v %v", claimed, err)
	}
	if err := r.store.ReleaseJobClaim(bg, first.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := r.store.ClaimJob(bg, w, a, 77, second.ID); !ok {
		t.Fatal("a released job could not be claimed")
	}
}

func TestAdoptionCreatesRefreshesAndRespectsLivePlans(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	w, a := workspace(wsA), ch(character)
	adopt := application.Adoption{Character: a, ItemID: 42, BlueprintType: product + 1, ProductType: product, ProductPerRun: 1,
		Kind: industry.Original, ME: 2, TE: 4, RecipeVersion: "R1",
		Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}}}
	first, err := r.store.AdoptBlueprintRow(bg, w, "00000000000000000000000000000001", adopt, now)
	if err != nil || first != "00000000000000000000000000000001" {
		t.Fatalf("first = %q %v", first, err)
	}
	items, err := r.store.AdoptedItems(bg, w, a)
	if err != nil || !items[42] {
		t.Fatalf("items = %v %v", items, err)
	}
	// Adopting again refreshes the same blueprint.
	adopt.ME = 9
	adopt.Materials = []industry.Material{{Type: tritanium, Base: 50}}
	again, err := r.store.AdoptBlueprintRow(bg, w, "00000000000000000000000000000002", adopt, now)
	if err != nil || again != first {
		t.Fatalf("again = %q %v", again, err)
	}
	bp, ok, err := r.store.Blueprint(bg, w, first)
	if err != nil || !ok || bp.ME != 9 || len(bp.Materials) != 1 || bp.Materials[0].Base != 50 {
		t.Fatalf("blueprint = %+v %v %v", bp, ok, err)
	}
	// A live plan freezes the blueprint: a later adoption changes nothing.
	plan, err := r.svc.CreatePlan(bg, w, planFor(first, 1))
	if err != nil {
		t.Fatal(err)
	}
	adopt.ME = 1
	if id2, err := r.store.AdoptBlueprintRow(bg, w, "00000000000000000000000000000003", adopt, now); err != nil || id2 != first {
		t.Fatalf("live adoption = %q %v", id2, err)
	}
	bp, _, _ = r.store.Blueprint(bg, w, first)
	if bp.ME != 9 {
		t.Fatalf("a live plan's blueprint changed: ME %d", bp.ME)
	}
	live, err := r.store.LiveAdoptedPlans(bg, w)
	if err != nil || len(live) != 1 || live[0].PlanID != plan.ID || live[0].ItemID != 42 || live[0].Character != a || live[0].Runs != 1 {
		t.Fatalf("live = %+v %v", live, err)
	}
	if other, _ := r.store.AdoptedItems(bg, workspace(wsB), a); len(other) != 0 {
		t.Fatal("another workspace sees adopted items")
	}
}

func TestErasingAWorkspaceRemovesOnlyItsRows(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	for _, w := range []string{wsA, wsB} {
		bp := mustBlueprint(t, r, w, original())
		if _, err := r.svc.CreatePlan(bg, workspace(w), planFor(bp.ID, 1)); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ReplaceSkills(bg, workspace(w), ch(character), now, observed(nil, application.SkillObs{ID: 3380, Level: 5})); err != nil {
			t.Fatal(err)
		}
		if err := r.store.SaveProfile(bg, workspace(w), profile("Home")); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := r.store.EraseWorkspace(bg, workspace(wsA))
	if err != nil || removed < 6 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	for _, table := range []string{"industry_blueprints", "industry_recipe_materials", "industry_plans", "industry_plan_inputs",
		"industry_character_skills", "industry_observation_state", "industry_facility_profiles"} {
		if n := r.count(`SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, wsA); n != 0 {
			t.Fatalf("%s kept %d rows", table, n)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM industry_blueprints WHERE workspace_id = $1`, wsB); n != 1 {
		t.Fatalf("the other workspace has %d blueprints", n)
	}
	// Running it again removes nothing and does not fail.
	if n, err := r.store.EraseWorkspace(bg, workspace(wsA)); err != nil || n != 0 {
		t.Fatalf("second erase = %d %v", n, err)
	}
}

func TestRemovingACharacterCancelsReservedPlansButKeepsInstalledJobs(t *testing.T) {
	r := newRig(t, map[id.Type]uint64{tritanium: 1000, pyerite: 100}, true)
	w := workspace(wsA)
	a := mustBlueprint(t, r, wsA, original())
	b := mustBlueprint(t, r, wsA, original())
	reserved := mustPlan(t, r, wsA, a.ID, 1)
	installed := mustPlan(t, r, wsA, b.ID, 1)
	if _, err := r.svc.Install(bg, w, installed.ID, installed.Version, r.plus(60)); err != nil {
		t.Fatal(err)
	}
	if err := r.store.PurgeRemovedCharacter(bg, w, ch(character)); err != nil {
		t.Fatal(err)
	}
	ov, err := r.svc.Overview(bg, w)
	if err != nil {
		t.Fatal(err)
	}
	status := func(planID string) industry.JobStatus {
		for _, p := range ov.Plans {
			if p.ID == planID {
				return p.Status
			}
		}
		t.Fatalf("plan %s missing", planID)
		return 0
	}
	if status(reserved.ID) != industry.Cancelled || status(installed.ID) != industry.Running {
		t.Fatalf("statuses = %v / %v", status(reserved.ID), status(installed.ID))
	}
	for _, bp := range ov.Blueprints {
		if bp.Owner != nil {
			t.Fatal("a blueprint kept its owner")
		}
	}
	// Inventory already dropped the character's reservations: nothing is left to settle.
	if n, err := r.svc.Recover(bg); err != nil || n != 0 {
		t.Fatalf("recover = %d %v", n, err)
	}
}

func TestRemovingACharacterDropsItsObservationsButNotProfiles(t *testing.T) {
	r := newRig(t, nil, true)
	w := workspace(wsA)
	for _, c := range []uint64{character, character + 1} {
		if err := r.store.ReplaceBlueprints(bg, w, ch(c), now, observed(nil, obsBlueprint(1, 1))); err != nil {
			t.Fatal(err)
		}
		if err := r.store.ReplaceSkills(bg, w, ch(c), now, observed(nil, application.SkillObs{ID: 3380, Level: 5})); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.SaveProfile(bg, w, profile("Home")); err != nil {
		t.Fatal(err)
	}
	// A blueprint adopted from the removed character loses the link to its observation.
	mustBlueprint(t, r, wsA, original())
	r.exec(`UPDATE industry_blueprints SET source_character_id = $2, source_item_id = 1 WHERE workspace_id = $1`, wsA, int64(character))
	if err := r.store.PurgeRemovedCharacter(bg, w, ch(character)); err != nil {
		t.Fatal(err)
	}
	rows := r.count(`SELECT (SELECT COUNT(*) FROM industry_character_blueprints WHERE workspace_id = $1)
+ (SELECT COUNT(*) FROM industry_character_skills WHERE workspace_id = $1)
+ (SELECT COUNT(*) FROM industry_facility_profiles WHERE workspace_id = $1)`, wsA)
	if rows != 3 {
		t.Fatalf("%d rows left, want the other character's two lists and the profile", rows)
	}
	if n := r.count(`SELECT COUNT(*) FROM industry_blueprints WHERE workspace_id = $1 AND source_item_id IS NOT NULL`, wsA); n != 0 {
		t.Fatalf("%d blueprints still link to the removed character's observation", n)
	}
}
