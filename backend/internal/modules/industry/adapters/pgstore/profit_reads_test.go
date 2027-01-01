package pgstore_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

// L04 T3 (ADR 0047): the industry reads the profit finder needs: owned manufacturing blueprints,
// a character's fee rates, and job time for a character. Figures are worked out by hand in the
// comments. The fixture is `full` (fill_test.go): an original (item 77, ME 10, TE 20) and a copy
// (item 78, ME 2, TE 20, 5 runs) of blueprint product+1, a recipe of 100 Tritanium and 10 Pyerite
// for 3,600 s per run, and skills Industry 5, Advanced Industry 4.

const (
	accountingSkill uint32 = 16622
	brokerSkill     uint32 = 3446
	otherCharacter         = 2_112_999_999
)

func candidates(t *testing.T, f *fillRig, ws string, limit int) []industry.OwnedCandidate {
	t.Helper()
	got, err := application.NewCandidates(f.store, f.clk).List(bg, workspace(ws), limit)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCandidatesListEveryOwnedBlueprintWithItsRecipeAndOwner(t *testing.T) {
	f := full(t, "")
	got := candidates(t, f, wsA, 10)
	five := uint64(5)
	fresh := industry.DataFreshness{Source: industry.SourceBlueprints, ObservedAt: ptr(f.clk.Now())}
	want := []industry.OwnedCandidate{
		{Character: me(), ItemID: meTenOriginal, BlueprintType: product + 1, ProductType: product, ProductPerRun: 1, BaseSeconds: 3600,
			// Materials come back ordered by type id.
			Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}},
			Kind:      industry.Original, ME: 10, TE: 20, Freshness: fresh},
		{Character: me(), ItemID: copyItem, BlueprintType: product + 1, ProductType: product, ProductPerRun: 1, BaseSeconds: 3600,
			Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}},
			Kind:      industry.Copy, ME: 2, TE: 20, RunsRemaining: &five, Freshness: fresh},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestASpentCopyIsNeverACandidate(t *testing.T) {
	f := full(t, "")
	zero := uint64(0)
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, workspace(wsA), me(), f.clk.Now(),
			observed(ptr(f.clk.Now()), fillBlueprint(meTenOriginal, 10, nil), fillBlueprint(copyItem, 2, &zero)))
	})
	got := candidates(t, f, wsA, 10)
	if len(got) != 1 || got[0].ItemID != meTenOriginal {
		t.Fatalf("a copy with no runs left must be left out, got %+v", got)
	}
}

func TestABlueprintWithoutAManufacturingRecipeIsNeverACandidate(t *testing.T) {
	f := full(t, "")
	// A blueprint type the SDE has no manufacturing recipe for (a reaction formula, say).
	other := fillBlueprint(900, 0, nil)
	other.Type = 99_999
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, workspace(wsA), me(), f.clk.Now(), observed(ptr(f.clk.Now()), fillBlueprint(meTenOriginal, 10, nil), other))
	})
	got := candidates(t, f, wsA, 10)
	if len(got) != 1 || got[0].BlueprintType != product+1 {
		t.Fatalf("got %+v", got)
	}
}

func TestCommittedRunsCountLivePlansOnTheAdoptedBlueprintOnly(t *testing.T) {
	f := full(t, "")
	plan := f.planned(t, 3) // adopts the original (item 77) and plans 3 runs
	got := candidates(t, f, wsA, 10)
	if got[0].ItemID != meTenOriginal || got[0].CommittedRuns != 3 {
		t.Fatalf("original: %+v", got[0])
	}
	if got[1].ItemID != copyItem || got[1].CommittedRuns != 0 {
		t.Fatalf("the copy has no plan: %+v", got[1])
	}
	// A cancelled plan commits nothing.
	if _, err := f.svc.Cancel(bg, workspace(wsA), plan.ID); err != nil {
		t.Fatal(err)
	}
	if got := candidates(t, f, wsA, 10); got[0].CommittedRuns != 0 {
		t.Fatalf("a cancelled plan still commits runs: %+v", got[0])
	}
}

type candidateKey struct {
	Blueprint id.Type
	Character id.Character
	Item      uint64
}

func keys(list []industry.OwnedCandidate) []candidateKey {
	out := make([]candidateKey, len(list))
	for i, c := range list {
		out[i] = candidateKey{c.BlueprintType, c.Character, c.ItemID}
	}
	return out
}

func TestCandidatesAreBoundedAndInATotalOrder(t *testing.T) {
	f := full(t, "")
	// A second recipe and a second character that owns one of each recipe.
	second := application.SDERecipe{BlueprintType: product + 50, ProductType: product + 49, ProductPerRun: 1, TimeSeconds: 60,
		Materials: []industry.Material{{Type: tritanium, Base: 1}}}
	first := sdeRecipe(product + 1)
	first.ProductType, first.ProductPerRun, first.TimeSeconds = product, 1, 3600
	first.Materials = []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}}
	must(t, func() error {
		_, err := f.store.ReplaceSDERecipes(bg, "R2", "v2", []application.SDERecipe{second, first}, f.clk.Now())
		return err
	})
	ofSecond := fillBlueprint(6, 0, nil)
	ofSecond.Type = product + 50
	must(t, func() error {
		return f.store.ReplaceBlueprints(bg, workspace(wsA), ch(otherCharacter), f.clk.Now(),
			observed(ptr(f.clk.Now()), ofSecond, fillBlueprint(5, 0, nil)))
	})
	all := candidates(t, f, wsA, 100)
	// Blueprint type, then character, then item id.
	want := []candidateKey{
		{product + 1, ch(character), meTenOriginal}, {product + 1, ch(character), copyItem}, {product + 1, ch(otherCharacter), 5},
		{product + 50, ch(otherCharacter), 6},
	}
	if !reflect.DeepEqual(keys(all), want) {
		t.Fatalf("order %v, want %v", keys(all), want)
	}
	// The limit keeps the first rows of the same order.
	for n := 1; n <= 3; n++ {
		if got := keys(candidates(t, f, wsA, n)); !reflect.DeepEqual(got, want[:n]) {
			t.Fatalf("limit %d = %v, want %v", n, got, want[:n])
		}
	}
	// Reading twice gives the same list.
	if !reflect.DeepEqual(candidates(t, f, wsA, 100), all) {
		t.Fatal("two reads of the same data disagree")
	}
}

func TestAnotherWorkspaceSeesNoCandidates(t *testing.T) {
	f := full(t, "")
	if got := candidates(t, f, wsB, 10); len(got) != 0 {
		t.Fatalf("workspace B sees %+v", got)
	}
}

func TestCandidatesNeedAPositiveLimit(t *testing.T) {
	f := full(t, "")
	for _, limit := range []int{0, -1} {
		if _, err := application.NewCandidates(f.store, f.clk).List(bg, workspace(wsA), limit); err == nil {
			t.Fatalf("limit %d must be refused", limit)
		}
	}
}

func TestCandidateFreshnessTurnsStaleAfterThreeSyncIntervals(t *testing.T) {
	f := full(t, "")
	if c := candidates(t, f, wsA, 1); c[0].Freshness.Stale {
		t.Fatal("a list synced now is not stale")
	}
	f.clk.Advance(91 * time.Minute) // the limit is 90 minutes
	for _, c := range candidates(t, f, wsA, 10) {
		if !c.Freshness.Stale || c.Freshness.Source != industry.SourceBlueprints {
			t.Fatalf("an old list must be stale: %+v", c.Freshness)
		}
	}
}

// ---- fee rates

func skillsAt(t *testing.T, f *fillRig, ws string, c id.Character, at clock.Millis, skills ...application.SkillObs) {
	t.Helper()
	must(t, func() error { return f.store.ReplaceSkills(bg, workspace(ws), c, at, observed(&at, skills...)) })
}

func rates(t *testing.T, f *fillRig, ws string, c id.Character) industry.CharacterFees {
	t.Helper()
	got, err := application.NewSelling(f.store, f.clk).Rates(bg, workspace(ws), c)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRatesFollowTheCharactersAccountingAndBrokerRelations(t *testing.T) {
	f := full(t, "")
	// Accounting 4: 8.00 % x (100 - 44) / 100 = 4.48 % = 448 bp. Broker Relations 3: 3.00 % - 0.90 % =
	// 2.10 % = 210 bp. Standings count as zero.
	skillsAt(t, f, wsA, me(), f.clk.Now(), application.SkillObs{ID: accountingSkill, Level: 4}, application.SkillObs{ID: brokerSkill, Level: 3},
		application.SkillObs{ID: 3380, Level: 5})
	got := rates(t, f, wsA, me())
	if !got.Rates.IsKnown() || got.Rates.Value != (industry.FeeRates{SalesTaxBP: 448, BrokerFeeBP: 210}) {
		t.Fatalf("%+v", got)
	}
	if got.Freshness.Source != industry.SourceSkills || got.Freshness.Stale {
		t.Fatalf("freshness %+v", got.Freshness)
	}
}

func TestASkillTheCharacterLacksIsLevelZeroNotUnknown(t *testing.T) {
	f := full(t, "") // skills are synced but hold neither Accounting nor Broker Relations
	got := rates(t, f, wsA, me())
	// Base rates: 8.00 % and 3.00 %.
	if !got.Rates.IsKnown() || got.Rates.Value != (industry.FeeRates{SalesTaxBP: 800, BrokerFeeBP: 300}) {
		t.Fatalf("%+v", got)
	}
}

func TestRatesAreUnknownWithoutSyncedSkills(t *testing.T) {
	f := full(t, "")
	got := rates(t, f, wsA, ch(otherCharacter)) // never synced
	if got.Rates.IsKnown() || !reflect.DeepEqual(got.Rates.Reasons, []industry.Unknown{{Kind: industry.NoSkills}}) {
		t.Fatalf("%+v", got.Rates)
	}
	if !got.Freshness.Stale || got.Freshness.ObservedAt != nil {
		t.Fatalf("never-synced skills are stale with no time: %+v", got.Freshness)
	}
}

func TestRatesAreUnknownFromStaleSkills(t *testing.T) {
	f := full(t, "")
	skillsAt(t, f, wsA, me(), f.clk.Now(), application.SkillObs{ID: accountingSkill, Level: 5})
	f.clk.Advance(18*time.Hour + time.Minute) // the limit is 18 hours
	got := rates(t, f, wsA, me())
	if got.Rates.IsKnown() || !reflect.DeepEqual(got.Rates.Reasons, []industry.Unknown{{Kind: industry.StaleSkills}}) {
		t.Fatalf("%+v", got.Rates)
	}
	if !got.Freshness.Stale || got.Freshness.ObservedAt == nil {
		t.Fatalf("%+v", got.Freshness)
	}
}

func TestAnotherWorkspacesSkillsAreNeverUsed(t *testing.T) {
	f := full(t, "")
	skillsAt(t, f, wsA, me(), f.clk.Now(), application.SkillObs{ID: accountingSkill, Level: 5})
	if got := rates(t, f, wsB, me()); got.Rates.IsKnown() {
		t.Fatalf("workspace B must not read workspace A's skills: %+v", got)
	}
}

// ---- job time for a character

func installReq(char id.Character, te uint8, runs uint64, profile string) application.InstallRequest {
	return application.InstallRequest{Blueprint: product + 1, Runs: runs, Profile: profile, Character: char, TE: te}
}

func estimate(t *testing.T, f *fillRig, ws string, req application.InstallRequest) application.InstallEstimate {
	t.Helper()
	got, err := application.NewInstalls(f.store, f.clk).Estimate(bg, workspace(ws), req)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestInstallWithACharacterGivesTheJobSecondsFromItsSkills(t *testing.T) {
	f := full(t, "")
	// One run: 3600 s x 0.60 (TE 20) x 0.85 (facility) x 0.80 (Industry 5) x 0.88 (Advanced Industry 4)
	// = 1292.5 -> 1293. Three runs: 3877.6 -> 3878.
	wantWhole(t, "one run", estimate(t, f, wsA, installReq(me(), 20, 1, "Home")).Seconds, 1293)
	wantWhole(t, "three runs", estimate(t, f, wsA, installReq(me(), 20, 3, "Home")).Seconds, 3878)
	// TE 0: 3600 x 0.85 x 0.80 x 0.88 = 2154.24 -> 2154.
	wantWhole(t, "TE 0", estimate(t, f, wsA, installReq(me(), 0, 1, "Home")).Seconds, 2154)
}

func TestTheInstallCostIsTheSameWithAndWithoutACharacter(t *testing.T) {
	f := full(t, "")
	with := estimate(t, f, wsA, installReq(me(), 20, 3, "Home"))
	without := estimate(t, f, wsA, application.InstallRequest{Blueprint: product + 1, Runs: 3, Profile: "Home"})
	if !reflect.DeepEqual(with.Cost, without.Cost) || with.Stale != without.Stale {
		t.Fatalf("with %+v, without %+v", with, without)
	}
	wantPrice(t, "install cost", with.Cost, 18_684)
}

func TestWithoutACharacterTheSecondsAreUnknown(t *testing.T) {
	f := full(t, "")
	got := estimate(t, f, wsA, application.InstallRequest{Blueprint: product + 1, Runs: 3, Profile: "Home"})
	wantReasons(t, "seconds", got.Seconds, industry.Unknown{Kind: industry.NoCharacter})
}

func TestSecondsNeedTheSkillsAndAFacilityProfile(t *testing.T) {
	f := full(t, "")
	// No profile named and two profiles saved: no facility.
	must(t, func() error {
		p := homeProfile()
		p.Name = "Other"
		return f.store.SaveProfile(bg, workspace(wsA), p)
	})
	wantReasons(t, "no facility", estimate(t, f, wsA, installReq(me(), 20, 1, "")).Seconds, industry.Unknown{Kind: industry.NoFacilityProfile})
	// A character whose skills were never synced.
	wantReasons(t, "no skills", estimate(t, f, wsA, installReq(ch(otherCharacter), 20, 1, "Home")).Seconds, industry.Unknown{Kind: industry.NoSkills})
	// Skills older than their limit.
	f.clk.Advance(19 * time.Hour)
	wantReasons(t, "stale skills", estimate(t, f, wsA, installReq(me(), 20, 1, "Home")).Seconds, industry.Unknown{Kind: industry.StaleSkills})
}

func TestSecondsNeverReadAnotherWorkspacesSkills(t *testing.T) {
	f := full(t, "")
	must(t, func() error { return f.store.SaveProfile(bg, workspace(wsB), homeProfile()) })
	wantReasons(t, "workspace B", estimate(t, f, wsB, installReq(me(), 20, 1, "Home")).Seconds, industry.Unknown{Kind: industry.NoSkills})
}

func TestSecondsTooLargeToComputeAreUnknownNotWrapped(t *testing.T) {
	f := full(t, "")
	got := estimate(t, f, wsA, installReq(me(), 20, 1<<62, "Home"))
	wantReasons(t, "seconds", got.Seconds, industry.Unknown{Kind: industry.TooLarge})
}
