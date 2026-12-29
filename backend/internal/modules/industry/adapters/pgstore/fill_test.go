package pgstore_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

// The expected figures in this file are worked out by hand in the comments.

const (
	meTenOriginal = 77
	copyItem      = 78
	system        = 30_000_142
)

type fillRig struct {
	*rig
	fill *application.FillService
}

func me() id.Character { return ch(character) }

func fillBlueprint(item uint64, me uint8, copyRuns *uint64) application.BlueprintObs {
	b := application.BlueprintObs{ItemID: item, Type: product + 1, LocationID: home, LocationFlag: "Hangar", Quantity: -1, Runs: -1, ME: me, TE: 20}
	if copyRuns != nil {
		b.Quantity, b.Runs = -2, int64(*copyRuns)
	}
	return b
}

func homeProfile() industry.FacilityProfile {
	return industry.FacilityProfile{Name: "Home", SystemID: system, FacilityTaxBP: 250, JobCostBonusBP: 300, SurchargeBP: 400,
		MaterialModifiersBP: []uint32{100}, TimeModifiersBP: []uint32{1500}}
}

// full has everything known: recipe, cost data, blueprints, skills, profile. Tests then remove parts.
func full(t *testing.T, checked string) *fillRig {
	t.Helper()
	r := newRig(t, map[id.Type]uint64{tritanium: 100_000, pyerite: 10_000}, true)
	n := r.clk.Now()
	w := workspace(wsA)
	recipe := application.SDERecipe{BlueprintType: product + 1, ProductType: product, ProductPerRun: 1, TimeSeconds: 3600,
		Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}}}
	must(t, func() error {
		_, err := r.store.ReplaceSDERecipes(bg, "R1", "v1", []application.SDERecipe{recipe}, n)
		return err
	})
	must(t, func() error {
		return r.store.ReplaceCostData(bg, []application.CostIndex{{SystemID: system, ManufacturingPPB: 40_000_000}},
			[]application.Price{{Type: tritanium, Adjusted: ptr(uint64(500))}, {Type: pyerite, Adjusted: ptr(uint64(1000))}}, &n, &n, n)
	})
	five := uint64(5)
	must(t, func() error {
		return r.store.ReplaceBlueprints(bg, w, me(), n, observed(&n, fillBlueprint(meTenOriginal, 10, nil), fillBlueprint(copyItem, 2, &five)))
	})
	// Industry 5, Advanced Industry 4, Mass Production 3, Advanced Mass Production 2.
	must(t, func() error {
		return r.store.ReplaceSkills(bg, w, me(), n, observed(&n, application.SkillObs{ID: 3380, Level: 5},
			application.SkillObs{ID: 3388, Level: 4}, application.SkillObs{ID: 3387, Level: 3}, application.SkillObs{ID: 24625, Level: 2}))
	})
	must(t, func() error { return r.store.ReplaceJobs(bg, w, me(), n, observed[application.JobObs](&n)) })
	must(t, func() error { return r.store.SaveProfile(bg, w, homeProfile()) })
	// The console service counts ids from 1; the fill service gets its own range so a hand-typed
	// and an adopted blueprint never share an id.
	ids := &hexIDs{}
	ids.n.Store(1_000_000)
	fill := application.NewFill(r.store, r.svc, r.clk, ids, application.FillSettings{FormulaCheckedVersion: checked})
	return &fillRig{rig: r, fill: fill}
}

func must(t *testing.T, fn func() error) {
	t.Helper()
	if err := fn(); err != nil {
		t.Fatal(err)
	}
}

func prefillReq(item, runs uint64, profile string) industry.PrefillRequest {
	return industry.PrefillRequest{Character: me(), ItemID: item, Runs: runs, Profile: profile}
}

func wantPrice(t *testing.T, name string, got industry.Known[money.Price], hundredths int64) {
	t.Helper()
	if !got.IsKnown() || got.Value.Hundredths() != hundredths {
		t.Fatalf("%s = %+v, want %d", name, got, hundredths)
	}
}

func wantWhole[T comparable](t *testing.T, name string, got industry.Known[T], want T) {
	t.Helper()
	if !got.IsKnown() || got.Value != want {
		t.Fatalf("%s = %+v, want %v", name, got, want)
	}
}

func wantReasons[T any](t *testing.T, name string, got industry.Known[T], want ...industry.Unknown) {
	t.Helper()
	if got.IsKnown() || !reflect.DeepEqual(got.Reasons, want) {
		t.Fatalf("%s = %+v, want unknown %v", name, got, want)
	}
}

func TestPrefillComputesEveryFigureFromEVEData(t *testing.T) {
	f := full(t, "")
	d, err := f.fill.Prefill(bg, workspace(wsA), prefillReq(meTenOriginal, 3, "Home"))
	if err != nil {
		t.Fatal(err)
	}
	// Materials by the P07 rule, ME 10 and a 1% facility reduction, 3 runs:
	// 100 x 3 x 0.90 x 0.99 = 267.3 -> 268;  10 x 3 x 0.90 x 0.99 = 26.73 -> 27.
	if want := []industry.Material{{Type: tritanium, Base: 268}, {Type: pyerite, Base: 27}}; !reflect.DeepEqual(d.Materials, want) {
		t.Fatalf("materials = %+v", d.Materials)
	}
	if !reflect.DeepEqual(d.FacilityModifiersBP, []uint32{100}) {
		t.Fatalf("modifiers = %v", d.FacilityModifiersBP)
	}
	// EIV = (100 x 5.00 + 10 x 10.00) x 3 runs = 1,800.00 ISK.
	wantPrice(t, "eiv", d.EIV, 180_000)
	// Rate = 4% x (1 - 3%) + 2.5% + 4% = 10.38%: 1,800.00 x 0.1038 = 186.84 ISK.
	wantPrice(t, "install cost", d.InstallCost, 18_684)
	// 3 runs x 3600 s = 10,800 s x 0.60 (TE 20) x 0.85 (facility) x 0.80 (Industry 5)
	// x 0.88 (Adv. 4) = 3877.6 -> 3878.
	wantWhole(t, "job seconds", d.JobSeconds, 3878)
	// 1 + 3 + 2 slots, no job running.
	wantWhole(t, "free slots", d.FreeSlots, 6)
	if d.RecipeVersion != "sde:R1" || d.ME != 10 || d.TE != 20 {
		t.Fatalf("draft = %+v", d)
	}
	if d.Formula != industry.NotYetChecked || d.Label != "formula not yet checked in game" {
		t.Fatalf("formula = %v %q", d.Formula, d.Label)
	}
	for _, x := range d.Freshness {
		if x.Stale {
			t.Fatalf("%v is stale", x.Source)
		}
	}
}

func TestTheLabelGoesOnlyWhenTheCheckedVersionMatches(t *testing.T) {
	for _, c := range []struct{ configured, label string }{{industry.FormulaVersion, ""}, {"l01-0", "formula not yet checked in game"}} {
		f := full(t, c.configured)
		d, err := f.fill.Prefill(bg, workspace(wsA), prefillReq(meTenOriginal, 1, "Home"))
		if err != nil || d.Label != c.label {
			t.Fatalf("%s: label %q, %v", c.configured, d.Label, err)
		}
	}
}

func TestWithoutSkillsTimeAndSlotsAreUnknownNotZero(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	if _, err := f.store.PurgeCharacterSources(bg, w, me(), []application.ObsSource{application.ObsBlueprints, application.ObsJobs, application.ObsSkills, application.ObsStandings}); err != nil {
		t.Fatal(err)
	}
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, w, me(), f.clk.Now(), observed(nil, fillBlueprint(meTenOriginal, 10, nil)))
	})
	d, err := f.fill.Prefill(bg, w, prefillReq(meTenOriginal, 3, "Home"))
	if err != nil {
		t.Fatal(err)
	}
	wantReasons(t, "job seconds", d.JobSeconds, industry.Unknown{Kind: industry.NoSkills})
	wantReasons(t, "free slots", d.FreeSlots, industry.Unknown{Kind: industry.NoSkills})
	// Cost does not depend on skills and is still known.
	wantPrice(t, "install cost", d.InstallCost, 18_684)
}

func TestAMissingIndexOrPriceMakesTheCostUnknownWithTheReason(t *testing.T) {
	f := full(t, "")
	must(t, func() error {
		return f.store.ReplaceCostData(bg, nil, []application.Price{{Type: tritanium, Adjusted: ptr(uint64(500))}, {Type: pyerite}}, nil, nil, f.clk.Now())
	})
	d, err := f.fill.Prefill(bg, workspace(wsA), prefillReq(meTenOriginal, 3, "Home"))
	if err != nil {
		t.Fatal(err)
	}
	wantReasons(t, "install cost", d.InstallCost, industry.Unknown{Kind: industry.NoCostIndex}, industry.Unknown{Kind: industry.NoAdjustedPrice, Type: pyerite})
	wantReasons(t, "eiv", d.EIV, industry.Unknown{Kind: industry.NoAdjustedPrice, Type: pyerite})
}

func TestWithoutAProfileCostAndTimeAreUnknownAndOnlyMEApplies(t *testing.T) {
	f := full(t, "")
	d, err := f.fill.Prefill(bg, workspace(wsA), prefillReq(meTenOriginal, 3, ""))
	if err != nil {
		t.Fatal(err)
	}
	// 100 x 3 x 0.90 = 270 and 10 x 3 x 0.90 = 27: no facility reduction.
	if want := []industry.Material{{Type: tritanium, Base: 270}, {Type: pyerite, Base: 27}}; !reflect.DeepEqual(d.Materials, want) {
		t.Fatalf("materials = %+v", d.Materials)
	}
	wantReasons(t, "install cost", d.InstallCost, industry.Unknown{Kind: industry.NoFacilityProfile})
	wantReasons(t, "job seconds", d.JobSeconds, industry.Unknown{Kind: industry.NoFacilityProfile})
	// Slots need no profile.
	wantWhole(t, "free slots", d.FreeSlots, 6)
}

func TestOldDataIsMarkedStale(t *testing.T) {
	f := full(t, "")
	f.clk.Advance(7 * 24 * time.Hour)
	d, err := f.fill.Prefill(bg, workspace(wsA), prefillReq(meTenOriginal, 1, "Home"))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Freshness) == 0 {
		t.Fatal("no freshness reported")
	}
	for _, x := range d.Freshness {
		if !x.Stale {
			t.Fatalf("%v is not stale after a week", x.Source)
		}
	}
}

func TestPrefillRefusesMoreRunsThanACopyHasAndUnknownThings(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	var inv *industry.InvalidError
	if _, err := f.fill.Prefill(bg, w, prefillReq(copyItem, 6, "Home")); !errors.As(err, &inv) {
		t.Fatalf("6 runs of a 5-run copy: %v", err)
	}
	if _, err := f.fill.Prefill(bg, w, prefillReq(copyItem, 5, "Home")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fill.Prefill(bg, w, prefillReq(999, 1, "")); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("unknown item: %v", err)
	}
	if _, err := f.fill.Prefill(bg, w, prefillReq(copyItem, 1, "Nowhere")); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("unknown profile: %v", err)
	}
}

func TestAdoptingTwiceIsOneRowWithTheObservedLevels(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	a, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal)
	if err != nil || a.ID != b.ID {
		t.Fatalf("second adoption = %+v %v", b, err)
	}
	if a.ME != 10 || a.TE != 20 || a.Kind != industry.Original || a.RecipeVersion != "sde:R1" || a.Owner == nil || *a.Owner != me() {
		t.Fatalf("adopted = %+v", a)
	}
	if want := []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}}; !reflect.DeepEqual(a.Materials, want) {
		t.Fatalf("materials = %+v", a.Materials)
	}
	cp, err := f.fill.AdoptBlueprint(bg, w, me(), copyItem)
	if err != nil || cp.Kind != industry.Copy || cp.RunsRemaining == nil || *cp.RunsRemaining != 5 {
		t.Fatalf("copy = %+v %v", cp, err)
	}
	ov, err := f.svc.Overview(bg, w)
	if err != nil || len(ov.Blueprints) != 2 {
		t.Fatalf("overview = %+v %v", ov, err)
	}
	seen, err := f.fill.ObservedBlueprints(bg, w, me())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range seen.Blueprints {
		if !b.Adopted {
			t.Fatalf("%d is not marked adopted", b.ItemID)
		}
	}
}

func TestAdoptingAgainAfterResearchRefreshesAFreeBlueprint(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	if _, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal); err != nil {
		t.Fatal(err)
	}
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, w, me(), f.clk.Now(), observed(nil, fillBlueprint(meTenOriginal, 6, nil)))
	})
	again, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal)
	if err != nil || again.ME != 6 {
		t.Fatalf("again = %+v %v", again, err)
	}
}

func TestABlueprintInALivePlanIsNeverChangedByAdopting(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	adopted, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreatePlan(bg, w, planFor(adopted.ID, 2)); err != nil {
		t.Fatal(err)
	}
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, w, me(), f.clk.Now(), observed(nil, fillBlueprint(meTenOriginal, 1, nil)))
	})
	again, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal)
	if err != nil || again.ID != adopted.ID || again.ME != 10 {
		t.Fatalf("again = %+v %v", again, err)
	}
}

func TestAdoptingLeavesAHandTypedBlueprintAlone(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	manual, err := f.svc.AddBlueprint(bg, w, original())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.fill.AdoptBlueprint(bg, w, me(), meTenOriginal); err != nil {
		t.Fatal(err)
	}
	ov, _ := f.svc.Overview(bg, w)
	if len(ov.Blueprints) != 2 {
		t.Fatalf("%d blueprints", len(ov.Blueprints))
	}
	for _, b := range ov.Blueprints {
		if b.ID == manual.ID && b.RecipeVersion != "test-recipe-1" {
			t.Fatalf("hand-typed blueprint changed: %+v", b)
		}
	}
}

func TestAdoptingNeedsARecipe(t *testing.T) {
	f := full(t, "")
	must(t, func() error { _, err := f.store.ReplaceSDERecipes(bg, "R2", "v2", nil, f.clk.Now()); return err })
	var inv *industry.InvalidError
	if _, err := f.fill.AdoptBlueprint(bg, workspace(wsA), me(), meTenOriginal); !errors.As(err, &inv) {
		t.Fatalf("err = %v", err)
	}
}

func fillJob(blueprintItem, runs uint64, status string, endsIn int64, n uint64, at clock.Millis) application.JobObs {
	p := product
	return application.JobObs{JobID: n, ActivityID: 1, BlueprintItemID: blueprintItem, BlueprintType: product + 1, ProductType: &p, Runs: runs,
		FacilityID: home, Status: status, Start: at - 1000, End: at + clock.Millis(endsIn)}
}

func (f *fillRig) planned(t *testing.T, runs uint64) industry.PlanView {
	t.Helper()
	adopted, err := f.fill.AdoptBlueprint(bg, workspace(wsA), me(), meTenOriginal)
	if err != nil {
		t.Fatal(err)
	}
	return mustPlan(t, f.rig, wsA, adopted.ID, runs)
}

func (f *fillRig) setJobs(t *testing.T, at *clock.Millis, jobs ...application.JobObs) {
	t.Helper()
	must(t, func() error { return f.store.ReplaceJobs(bg, workspace(wsA), me(), f.clk.Now(), observed(at, jobs...)) })
}

func (f *fillRig) matched(t *testing.T) []industry.PlanJobMatch {
	t.Helper()
	got, err := f.fill.Reconcile(bg, workspace(wsA))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReconcileReportsRunningFinishedAndMissingJobs(t *testing.T) {
	f := full(t, "")
	plan := f.planned(t, 3)
	n := f.clk.Now()
	if got := f.matched(t); len(got) != 1 || got[0].Kind != industry.NoJobSeen {
		t.Fatalf("no job: %+v", got)
	}
	f.setJobs(t, &n, fillJob(meTenOriginal, 3, "active", 60_000, 1, n))
	got := f.matched(t)
	if got[0].PlanID != plan.ID || got[0].Kind != industry.JobRunning || got[0].EndsAt != n+60_000 {
		t.Fatalf("running: %+v", got)
	}
	// Its end time passed, or ESI says ready: finished, not delivered.
	f.setJobs(t, &n, fillJob(meTenOriginal, 3, "ready", 60_000, 1, n))
	if got := f.matched(t); got[0].Kind != industry.JobReadyToDeliver {
		t.Fatalf("ready: %+v", got)
	}
	f.setJobs(t, &n, fillJob(meTenOriginal, 3, "active", -5, 1, n))
	if got := f.matched(t); got[0].Kind != industry.JobReadyToDeliver {
		t.Fatalf("ended: %+v", got)
	}
}

func TestReconcileIgnoresOtherRunCountsAndAmbiguousJobs(t *testing.T) {
	f := full(t, "")
	f.planned(t, 3)
	n := f.clk.Now()
	f.setJobs(t, nil, fillJob(meTenOriginal, 4, "active", 1000, 1, n))
	if got := f.matched(t); got[0].Kind != industry.NoJobSeen {
		t.Fatalf("other run count: %+v", got)
	}
	f.setJobs(t, nil, fillJob(meTenOriginal, 3, "active", 1000, 1, n), fillJob(meTenOriginal, 3, "active", 2000, 2, n))
	if got := f.matched(t); got[0].Kind != industry.NoJobSeen {
		t.Fatalf("two candidates: %+v", got)
	}
}

func TestInstallFromJobTakesTheObservedEndTimeAndNeverConsumesByItself(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	plan := f.planned(t, 3)
	n := f.clk.Now()
	// Nothing is installed just because a job appeared.
	f.setJobs(t, nil, fillJob(meTenOriginal, 3, "active", 60_000, 1, n))
	f.matched(t)
	before, _ := f.svc.Overview(bg, w)
	if before.Plans[0].Status != industry.Reserved {
		t.Fatalf("status = %v", before.Plans[0].Status)
	}
	view, err := f.fill.InstallFromJob(bg, w, plan.ID, plan.Version)
	if err != nil || view.Status != industry.Running || view.EndsAt == nil || *view.EndsAt != n+60_000 {
		t.Fatalf("view = %+v %v", view, err)
	}
}

func TestInstallFromJobWithoutAMatchingJobIsRefused(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	plan := f.planned(t, 3)
	var inv *industry.InvalidError
	if _, err := f.fill.InstallFromJob(bg, w, plan.ID, plan.Version); !errors.As(err, &inv) {
		t.Fatalf("err = %v", err)
	}
	if ov, _ := f.svc.Overview(bg, w); ov.Plans[0].Status != industry.Reserved {
		t.Fatalf("status = %v", ov.Plans[0].Status)
	}
}

func TestTheJobTimeCoversEveryRequestedRun(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	one, err1 := f.fill.Prefill(bg, w, prefillReq(meTenOriginal, 1, "Home"))
	three, err2 := f.fill.Prefill(bg, w, prefillReq(meTenOriginal, 3, "Home"))
	many, err3 := f.fill.Prefill(bg, w, prefillReq(meTenOriginal, 1_000_000, "Home"))
	if err := errors.Join(err1, err2, err3); err != nil {
		t.Fatal(err)
	}
	// One run: 3600 s x 0.60 x 0.85 x 0.80 x 0.88 = 1292.5 -> 1293. Three runs: 3877.6 -> 3878.
	wantWhole(t, "one run", one.JobSeconds, 1293)
	wantWhole(t, "three runs", three.JobSeconds, 3878)
	// The largest run count of a plan still has a figure, not a silent overflow.
	wantWhole(t, "a million runs", many.JobSeconds, 1_292_544_000)
}

func TestAJobThatInstalledOnePlanNeverInstallsTheNext(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	first := f.planned(t, 3)
	n := f.clk.Now()
	f.setJobs(t, nil, fillJob(meTenOriginal, 3, "active", 60_000, 1, n))
	installed, err := f.fill.InstallFromJob(bg, w, first.ID, first.Version)
	if err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(61 * time.Second)
	if _, err := f.svc.Deliver(bg, w, installed.ID, 3); err != nil {
		t.Fatal(err)
	}

	// The same job is still in ESI's cached list when the pilot plans the next run.
	second := f.planned(t, 3)
	seen := f.matched(t)
	if len(seen) != 1 || seen[0].PlanID != second.ID || seen[0].Kind != industry.NoJobSeen {
		t.Fatalf("seen = %+v", seen)
	}
	var inv *industry.InvalidError
	if _, err := f.fill.InstallFromJob(bg, w, second.ID, second.Version); !errors.As(err, &inv) {
		t.Fatalf("install from a claimed job: %v", err)
	}
	ov, _ := f.svc.Overview(bg, w)
	reserved := 0
	for _, p := range ov.Plans {
		if p.Status == industry.Reserved {
			reserved++
		}
	}
	if reserved != 1 {
		t.Fatalf("%d reserved plans", reserved)
	}

	// A job that ESI really started for the second plan still installs it.
	f.setJobs(t, nil, fillJob(meTenOriginal, 3, "active", 60_000, 1, n), fillJob(meTenOriginal, 3, "active", 90_000, 2, n))
	view, err := f.fill.InstallFromJob(bg, w, second.ID, second.Version)
	if err != nil || view.EndsAt == nil || *view.EndsAt != n+90_000 {
		t.Fatalf("view = %+v %v", view, err)
	}
}

func TestAFailedInstallFreesTheJobForAnotherTry(t *testing.T) {
	f := full(t, "")
	w := workspace(wsA)
	plan := f.planned(t, 3)
	n := f.clk.Now()
	f.setJobs(t, nil, fillJob(meTenOriginal, 3, "active", 60_000, 1, n))
	if _, err := f.fill.InstallFromJob(bg, w, plan.ID, plan.Version+7); err == nil {
		t.Fatal("a stale version installed")
	}
	if _, err := f.fill.InstallFromJob(bg, w, plan.ID, plan.Version); err != nil {
		t.Fatal(err)
	}
}
