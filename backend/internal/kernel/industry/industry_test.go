package industry_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
)

func TestTheLabelShowsUntilTheExactVersionIsConfigured(t *testing.T) {
	for _, configured := range []string{"", "l01-0", "L01-1", " l01-1", "l01-2"} {
		s := industry.FormulaStatusOf(configured)
		if s != industry.NotYetChecked || s.Label() != "formula not yet checked in game" {
			t.Fatalf("%q: status %v label %q", configured, s, s.Label())
		}
	}
	s := industry.FormulaStatusOf(industry.FormulaVersion)
	if s != industry.Checked || s.Label() != "" || industry.FormulaVersion != "l01-1" {
		t.Fatalf("exact version: %v %q", s, s.Label())
	}
}

func TestAnUnknownFigureIsNeverZero(t *testing.T) {
	k := industry.Lack[uint64](industry.Unknown{Kind: industry.NoCostIndex})
	if k.IsKnown() {
		t.Fatal("a figure with reasons is unknown")
	}
	if !industry.Have(uint64(0)).IsKnown() {
		t.Fatal("zero is a known value")
	}
}
