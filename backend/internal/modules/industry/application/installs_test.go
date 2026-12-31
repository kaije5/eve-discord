package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

const (
	hull      id.Type = 100
	hullBP    id.Type = 101
	tritanium id.Type = 34
	pyerite   id.Type = 35
	sys       uint32  = 30000142
)

var testWS = func() id.Workspace {
	w, err := id.ParseWorkspace("0123456789abcdef0123456789abcdef")
	if err != nil {
		panic(err)
	}
	return w
}()

var errDown = errors.New("store down")

// installStore answers only what the install estimate reads; anything else panics on the nil
// interface, which proves the estimate reads nothing more.
type installStore struct {
	application.FillStore
	recipe   *application.StoredRecipe
	profiles []industry.FacilityProfile
	index    *uint64
	prices   map[id.Type]*uint64
	state    *application.CostState
	fail     string
}

func (s *installStore) down(op string) error {
	if s.fail == op {
		return errDown
	}
	return nil
}

func (s *installStore) SDERecipe(context.Context, id.Type) (application.StoredRecipe, string, bool, error) {
	if err := s.down("recipe"); err != nil {
		return application.StoredRecipe{}, "", false, err
	}
	if s.recipe == nil {
		return application.StoredRecipe{}, "", false, nil
	}
	return *s.recipe, "r1", true, nil
}

func (s *installStore) Profiles(context.Context, id.Workspace) ([]industry.FacilityProfile, error) {
	return s.profiles, s.down("profiles")
}

func (s *installStore) CostIndex(context.Context, uint32) (uint64, bool, error) {
	if err := s.down("index"); err != nil {
		return 0, false, err
	}
	if s.index == nil {
		return 0, false, nil
	}
	return *s.index, true, nil
}

func (s *installStore) AdjustedPrices(context.Context, []id.Type) (map[id.Type]*uint64, error) {
	return s.prices, s.down("prices")
}

func (s *installStore) CostState(context.Context) (application.CostState, bool, error) {
	if err := s.down("state"); err != nil {
		return application.CostState{}, false, err
	}
	if s.state == nil {
		return application.CostState{}, false, nil
	}
	return *s.state, true, nil
}

func u(v uint64) *uint64 { return &v }

const now clock.Millis = 1_000_000_000

// goodStore: 100 tritanium and 50 pyerite per run; adjusted prices 20.00 and 10.00 ISK; a
// facility with a 10% tax in a system whose index is 3.57%.
func goodStore() *installStore {
	return &installStore{
		recipe: &application.StoredRecipe{BlueprintType: hullBP, ProductType: hull, ProductPerRun: 1, TimeSeconds: 600,
			Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 50}}},
		profiles: []industry.FacilityProfile{{Name: "home", SystemID: sys, FacilityTaxBP: 1_000}},
		index:    u(35_700_000),
		prices:   map[id.Type]*uint64{tritanium: u(2_000), pyerite: u(1_000)},
		state:    &application.CostState{LoadedAt: now - clock.Millis(time.Hour.Milliseconds())},
	}
}

func estimate(t *testing.T, s *installStore, runs uint64) (application.InstallEstimate, error) {
	t.Helper()
	i := application.NewInstalls(s, clock.NewManual(now))
	return i.Estimate(context.Background(), testWS, application.InstallRequest{Blueprint: hullBP, Runs: runs})
}

func estimateFor(t *testing.T, s *installStore, profile string) (application.InstallEstimate, error) {
	t.Helper()
	i := application.NewInstalls(s, clock.NewManual(now))
	return i.Estimate(context.Background(), testWS, application.InstallRequest{Blueprint: hullBP, Runs: 3, Profile: profile})
}

func TestANamedProfileWinsAndNoProfileKeepsTheSingleProfileRule(t *testing.T) {
	// Two profiles: without a name the cost is unknown; with a name it is that profile's own.
	// "other" has a 20% tax: 750,000 * (3.57% + 20%) = 176,775.
	s := goodStore()
	s.profiles = append(s.profiles, industry.FacilityProfile{Name: "other", SystemID: sys, FacilityTaxBP: 2_000})
	if e, err := estimateFor(t, s, ""); err != nil || e.Cost.IsKnown() {
		t.Fatalf("two profiles and no name must stay unknown: %+v %v", e.Cost, err)
	}
	for name, want := range map[string]int64{"home": 101_775, "other": 176_775} {
		e, err := estimateFor(t, s, name)
		if err != nil || !e.Cost.IsKnown() || e.Cost.Value.Hundredths() != want {
			t.Fatalf("%s: %+v %v, want %d", name, e.Cost, err, want)
		}
	}
	// One profile and no name: the old rule.
	if e, err := estimateFor(t, goodStore(), ""); err != nil || !e.Cost.IsKnown() || e.Cost.Value.Hundredths() != 101_775 {
		t.Fatalf("%+v %v", e.Cost, err)
	}
}

func TestANamedProfileThatIsGoneIsUnknownAndNeverAnotherProfile(t *testing.T) {
	// The workspace has exactly one profile, "home". A setting that names "old" must not quietly
	// fall back to it: the pilot chose a facility, and a figure for a different one would mislead.
	for _, name := range []string{"old", "HOME", "home "} {
		e, err := estimateFor(t, goodStore(), name)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range e.Cost.Reasons {
			found = found || r.Kind == industry.NoFacilityProfile
		}
		if e.Cost.IsKnown() || !found {
			t.Fatalf("%q: %+v", name, e.Cost)
		}
	}
	none := goodStore()
	none.profiles = nil
	if e, err := estimateFor(t, none, "home"); err != nil || e.Cost.IsKnown() {
		t.Fatalf("%+v %v", e.Cost, err)
	}
}

func TestTheInstallCostWithoutAPlanIsTheFormulaOnTheFacilityProfile(t *testing.T) {
	// EIV = (100*2000 + 50*1000) * 3 runs = 750,000 hundredths. Rate = 3.57% index + 10% tax =
	// 13.57%. 750,000 * 0.1357 = 101,775 exactly.
	e, err := estimate(t, goodStore(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if !e.Cost.IsKnown() || e.Cost.Value.Hundredths() != 101_775 || e.Stale {
		t.Fatalf("%+v", e)
	}
}

func TestEveryMissingInputIsNamedAndNeverZero(t *testing.T) {
	cases := []struct {
		name string
		edit func(*installStore)
		want industry.Unknown
	}{
		{"no profile", func(s *installStore) { s.profiles = nil }, industry.Unknown{Kind: industry.NoFacilityProfile}},
		// Two profiles and no way to say which one the tree means: do not pick one.
		{"two profiles", func(s *installStore) {
			s.profiles = append(s.profiles, industry.FacilityProfile{Name: "other", SystemID: sys})
		}, industry.Unknown{Kind: industry.NoFacilityProfile}},
		{"no cost index", func(s *installStore) { s.index = nil }, industry.Unknown{Kind: industry.NoCostIndex}},
		{"no adjusted price", func(s *installStore) { delete(s.prices, pyerite) }, industry.Unknown{Kind: industry.NoAdjustedPrice, Type: pyerite}},
		{"an adjusted price ESI listed without a value", func(s *installStore) { s.prices[tritanium] = nil },
			industry.Unknown{Kind: industry.NoAdjustedPrice, Type: tritanium}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := goodStore()
			c.edit(s)
			e, err := estimate(t, s, 3)
			if err != nil {
				t.Fatal(err)
			}
			if e.Cost.IsKnown() {
				t.Fatalf("unknown must not become a cost: %+v", e.Cost)
			}
			found := false
			for _, r := range e.Cost.Reasons {
				found = found || r == c.want
			}
			if !found {
				t.Fatalf("reasons %v, want %v", e.Cost.Reasons, c.want)
			}
		})
	}
}

func TestACostTooLargeToComputeIsUnknownTooLarge(t *testing.T) {
	s := goodStore()
	s.prices = map[id.Type]*uint64{tritanium: u(1 << 62), pyerite: u(1 << 62)}
	s.recipe.Materials[0].Base = 1 << 30
	e, err := estimate(t, s, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	if e.Cost.IsKnown() || len(e.Cost.Reasons) == 0 || e.Cost.Reasons[0].Kind != industry.TooLarge {
		t.Fatalf("%+v", e.Cost)
	}
	// A product that fits an unsigned figure but not a signed price is refused the same way.
	s = goodStore()
	s.prices = map[id.Type]*uint64{tritanium: u(1 << 62), pyerite: u(1 << 62)}
	s.recipe.Materials[0].Base = 1 << 20
	s.profiles[0].FacilityTaxBP = 100_000
	e, err = estimate(t, s, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if e.Cost.IsKnown() || e.Cost.Reasons[0].Kind != industry.TooLarge {
		t.Fatalf("%+v", e.Cost)
	}
}

func TestCostDataOlderThanItsLimitOrNeverLoadedIsStale(t *testing.T) {
	old := goodStore()
	old.state = &application.CostState{LoadedAt: now - clock.Millis((3*time.Hour + time.Second).Milliseconds())}
	if e, err := estimate(t, old, 1); err != nil || !e.Cost.IsKnown() || !e.Stale {
		t.Fatalf("older than three hours: %+v %v", e, err)
	}
	edge := goodStore()
	edge.state = &application.CostState{LoadedAt: now - clock.Millis((3 * time.Hour).Milliseconds())}
	if e, err := estimate(t, edge, 1); err != nil || e.Stale {
		t.Fatalf("exactly at the limit is still fresh, as industry's own freshness rule: %+v %v", e, err)
	}
	none := goodStore()
	none.state = nil
	if e, err := estimate(t, none, 1); err != nil || !e.Stale {
		t.Fatalf("no load record: %+v %v", e, err)
	}
}

func TestAStoreThatFailsFailsTheEstimate(t *testing.T) {
	for _, op := range []string{"recipe", "profiles", "index", "prices", "state"} {
		t.Run(op, func(t *testing.T) {
			s := goodStore()
			s.fail = op
			if _, err := estimate(t, s, 1); err == nil {
				t.Fatal("a failed read must fail the estimate, not become unknown")
			}
		})
	}
}

func TestAnEstimateNeedsARecipeAndAtLeastOneRun(t *testing.T) {
	s := goodStore()
	s.recipe = nil
	if _, err := estimate(t, s, 1); !errors.Is(err, industry.ErrNotFound) {
		t.Fatalf("no recipe: %v", err)
	}
	var invalid *industry.InvalidError
	if _, err := estimate(t, goodStore(), 0); !errors.As(err, &invalid) {
		t.Fatalf("zero runs: %v", err)
	}
}
