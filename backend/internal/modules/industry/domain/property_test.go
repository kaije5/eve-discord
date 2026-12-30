package domain_test

import (
	"math/big"
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

func mods(t *rapid.T, label string) []uint32 {
	return rapid.SliceOfN(rapid.Uint32Range(0, 10_000), 0, domain.MaxModifiers).Draw(t, label)
}

func TestNeverBelowRunsAndMoreEfficiencyNeverNeedsMore(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.Uint64Range(0, 100_000).Draw(t, "base")
		runs := rapid.Uint64Range(1, 5_000).Draw(t, "runs")
		me := rapid.Uint8Range(0, 9).Draw(t, "me")
		m := mods(t, "mods")
		lo, err1 := domain.MaterialNeed(base, runs, me, m)
		hi, err2 := domain.MaterialNeed(base, runs, me+1, m)
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if lo < runs || hi < runs {
			t.Fatalf("need below runs: %d %d runs %d", lo, hi, runs)
		}
		if hi > lo {
			t.Fatalf("ME %d needs %d, ME %d needs %d", me, lo, me+1, hi)
		}
	})
}

// Splitting a job is NOT always dearer. The rule rounds to two decimals before the ceiling, so the
// whole job and its parts round at different places: base 72811, ME 7, one 3.14 % modifier needs
// 131176.006 for two runs (round2 gives 131176.01, ceiling 131177) but 65588.003 for one run
// (round2 gives 65588.00, ceiling 65588), and two such jobs need 131176, one less. Rust agrees
// (contracts/cases/industry-rules, split_counterexample_*). What is true: each part's two-decimal
// rounding moves its value by at most half a hundredth, so the parts together can undercut the
// whole by at most one unit, and when the floor of one per run decides, never.
func TestSplittingAJobNeverSavesMoreThanOneUnit(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.Uint64Range(1, 100_000).Draw(t, "base")
		a := rapid.Uint64Range(1, 2_000).Draw(t, "a")
		b := rapid.Uint64Range(1, 2_000).Draw(t, "b")
		me := rapid.Uint8Range(0, 10).Draw(t, "me")
		m := mods(t, "mods")
		whole, e0 := domain.MaterialNeed(base, a+b, me, m)
		pa, e1 := domain.MaterialNeed(base, a, me, m)
		pb, e2 := domain.MaterialNeed(base, b, me, m)
		if e0 != nil || e1 != nil || e2 != nil {
			t.Fatal(e0, e1, e2)
		}
		if pa+pb+1 < whole {
			t.Fatalf("split %d+%d undercuts whole %d by more than one", pa, pb, whole)
		}
	})
}

// Fixed-input regression for the counter-example rapid found (seed 11740111968776678516): the
// split costs one unit less than the whole job. Expected values were computed independently with
// exact fractions and are the Rust reference's answers (shared cases).
func TestSplittingCanSaveOneUnitFixedCounterExample(t *testing.T) {
	mods := []uint32{314}
	whole, err := domain.MaterialNeed(72811, 2, 7, mods)
	if err != nil || whole != 131177 {
		t.Fatalf("whole = %d, %v; want 131177", whole, err)
	}
	part, err := domain.MaterialNeed(72811, 1, 7, mods)
	if err != nil || part != 65588 {
		t.Fatalf("part = %d, %v; want 65588", part, err)
	}
	if 2*part != whole-1 {
		t.Fatalf("split %d, whole %d: expected the split to be one less", 2*part, whole)
	}
}

func TestInstallCostIsMonotoneInValueAndBonus(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.Uint64Range(0, 1<<58).Draw(t, "a")
		b := rapid.Uint64Range(0, 1<<58).Draw(t, "b")
		lo, hi := min(a, b), max(a, b)
		in := domain.CostInputs{CostIndexPPB: 40_000_000, JobCostBonusBP: 300, FacilityTaxBP: 250, SurchargeBP: 400}
		cl, e1 := domain.InstallCost(new(big.Int).SetUint64(lo), in)
		ch, e2 := domain.InstallCost(new(big.Int).SetUint64(hi), in)
		if e1 != nil || e2 != nil || cl > ch {
			t.Fatalf("cost(%d)=%d cost(%d)=%d %v %v", lo, cl, hi, ch, e1, e2)
		}
		x := rapid.Uint32Range(0, 10_000).Draw(t, "x")
		y := rapid.Uint32Range(0, 10_000).Draw(t, "y")
		bl, bh := min(x, y), max(x, y)
		cost := func(bonus uint32) uint64 {
			in.JobCostBonusBP = bonus
			c, err := domain.InstallCost(new(big.Int).SetUint64(hi), in)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		if cost(bh) > cost(bl) {
			t.Fatalf("bonus %d costs more than %d", bh, bl)
		}
	})
}

func TestJobTimeStaysBetweenOneSecondAndBase(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		base := rapid.Uint64Range(1, 100_000_000).Draw(t, "base")
		te := rapid.Uint8Range(0, 20).Draw(t, "te")
		ind := rapid.Uint8Range(0, 5).Draw(t, "ind")
		adv := rapid.Uint8Range(0, 5).Draw(t, "adv")
		got, err := domain.JobSeconds(base, te, mods(t, "mods"), ind, adv)
		if err != nil || got < 1 || got > base {
			t.Fatalf("got %d, %v for base %d", got, err, base)
		}
	})
}

func TestBrokerFeeStaysBetweenFloorAndBase(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		fee := domain.BrokerFeeBP(rapid.Uint8Range(0, 9).Draw(t, "br"),
			rapid.Int32Range(-20_000, 20_000).Draw(t, "f"), rapid.Int32Range(-20_000, 20_000).Draw(t, "c"))
		if fee < 100 || fee > 300 {
			t.Fatalf("fee %d", fee)
		}
	})
}
