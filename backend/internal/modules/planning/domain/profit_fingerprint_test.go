package domain_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func baseFingerprint() domain.FingerprintInput {
	return domain.FingerprintInput{
		Blueprint: 1001, ME: 10, TE: 20, RunsLeft: 50, HasRunsLeft: true, Owner: 7, Owned: true,
		RecipeVersion: "sde-1", FacilityProfile: "station", Basis: domain.SaleInstant, BatchRuns: 10,
		Hubs: []uint64{60003760, 60008494}, BuildLocation: "structure:9",
	}
}

// Every input that changes the result changes the fingerprint, so a dismissal ends when the
// structure behind the row changes (design 4.8).
func TestFingerprintChangesWithEveryInput(t *testing.T) {
	base := domain.Fingerprint(baseFingerprint())
	if base != domain.Fingerprint(baseFingerprint()) {
		t.Fatal("the fingerprint is not repeatable")
	}
	for name, mutate := range map[string]func(*domain.FingerprintInput){
		"blueprint":       func(f *domain.FingerprintInput) { f.Blueprint++ },
		"me":              func(f *domain.FingerprintInput) { f.ME++ },
		"te":              func(f *domain.FingerprintInput) { f.TE++ },
		"runs left":       func(f *domain.FingerprintInput) { f.RunsLeft++ },
		"runs left known": func(f *domain.FingerprintInput) { f.HasRunsLeft = false },
		"owner":           func(f *domain.FingerprintInput) { f.Owner++ },
		"owned":           func(f *domain.FingerprintInput) { f.Owned = false },
		"borrowed":        func(f *domain.FingerprintInput) { f.Borrowed = 9 },
		"recipe version":  func(f *domain.FingerprintInput) { f.RecipeVersion = "sde-2" },
		"facility":        func(f *domain.FingerprintInput) { f.FacilityProfile = "other" },
		"basis":           func(f *domain.FingerprintInput) { f.Basis = domain.SaleListed },
		"batch runs":      func(f *domain.FingerprintInput) { f.BatchRuns++ },
		"a hub added":     func(f *domain.FingerprintInput) { f.Hubs = append(f.Hubs, 60011866) },
		"a hub swapped":   func(f *domain.FingerprintInput) { f.Hubs = []uint64{60003760, 60011866} },
		"build location":  func(f *domain.FingerprintInput) { f.BuildLocation = "structure:10" },
	} {
		in := baseFingerprint()
		in.Hubs = append([]uint64(nil), in.Hubs...)
		mutate(&in)
		if domain.Fingerprint(in) == base {
			t.Errorf("changing %s does not change the fingerprint", name)
		}
	}
}

func TestFingerprintIgnoresHubOrderAndDoesNotTouchItsInput(t *testing.T) {
	a, b := baseFingerprint(), baseFingerprint()
	b.Hubs = []uint64{60008494, 60003760}
	if domain.Fingerprint(a) != domain.Fingerprint(b) {
		t.Fatal("the hub list is a set")
	}
	if b.Hubs[0] != 60008494 {
		t.Fatal("the input slice was reordered")
	}
}

// Two text fields must not blur into one another.
func TestFingerprintKeepsTextFieldsApart(t *testing.T) {
	a, b := baseFingerprint(), baseFingerprint()
	a.RecipeVersion, a.FacilityProfile = "ab", "c"
	b.RecipeVersion, b.FacilityProfile = "a", "bc"
	if domain.Fingerprint(a) == domain.Fingerprint(b) {
		t.Fatal("the fields are ambiguous")
	}
}
