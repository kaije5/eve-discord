package pgstore_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// profiles is the industry read of the facility profile names, per workspace.
type profiles struct {
	mu   sync.Mutex
	by   map[string][]string
	down error
}

func (p *profiles) Names(_ context.Context, a actor.Actor) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down != nil {
		return nil, p.down
	}
	return append([]string(nil), p.by[a.Workspace().String()]...), nil
}

// recordingInstalls remembers the jobs it was asked about.
type recordingInstalls struct {
	mu   sync.Mutex
	jobs []application.InstallJob
}

func (r *recordingInstalls) Install(_ context.Context, _ actor.Actor, j application.InstallJob) (application.InstallQuote, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, j)
	c, _ := money.NewPrice(100_000)
	return application.InstallQuote{Cost: money.Known(c)}, nil
}

func profileRig(t *testing.T, ins application.Installs) (*treeRig, *profiles) {
	t.Helper()
	r := pricedRig(t, ins)
	pf := &profiles{by: map[string][]string{wsA: {"Home", "Outpost"}, wsB: {"Elsewhere"}}}
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.Installs = ins; d.Profiles = pf })
	return r, pf
}

func hubsOnly() application.HubSettings {
	return application.HubSettings{Hubs: []uint64{hubA, hubB}, ValuationHub: hubA}
}

func TestTheFacilityProfileOfATreeIsASettingOfTheWorkspace(t *testing.T) {
	r, _ := profileRig(t, &recordingInstalls{})
	ctx := context.Background()
	s := hubsOnly()
	s.FacilityProfile = "Home"
	got, err := r.trees.SetSettings(ctx, r.a, s)
	if err != nil || got.FacilityProfile != "Home" {
		t.Fatalf("%+v %v", got, err)
	}
	if again, err := r.trees.Settings(ctx, r.a); err != nil || again.FacilityProfile != "Home" {
		t.Fatalf("not stored: %+v %v", again, err)
	}
	if other, err := r.trees.Settings(ctx, r.b); err != nil || other.FacilityProfile != "" {
		t.Fatalf("another workspace must not see it: %+v %v", other, err)
	}
	// A save without the profile clears it: the old single-profile rule applies again.
	if cleared, err := r.trees.SetSettings(ctx, r.a, hubsOnly()); err != nil || cleared.FacilityProfile != "" {
		t.Fatalf("%+v %v", cleared, err)
	}
}

func TestAFacilityProfileThatIsNotTheWorkspacesIsRefusedAndNothingIsSaved(t *testing.T) {
	r, pf := profileRig(t, &recordingInstalls{})
	ctx := context.Background()
	for name, profile := range map[string]string{
		"another workspace's profile":   "Elsewhere",
		"a profile that does not exist": "Nope",
		"a name in the wrong case":      "home",
		"too long":                      strings.Repeat("x", 81),
	} {
		s := hubsOnly()
		s.FacilityProfile = profile
		if _, err := r.trees.SetSettings(ctx, r.a, s); !isInvalid(err) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// The rig saved two hubs and no profile; a refused save changes neither.
	if saved, err := r.trees.Settings(ctx, r.a); err != nil || len(saved.Hubs) != 2 || saved.FacilityProfile != "" {
		t.Fatalf("a refused save wrote something: %+v %v", saved, err)
	}
	pf.down = errDown
	s := hubsOnly()
	s.FacilityProfile = "Home"
	if _, err := r.trees.SetSettings(ctx, r.a, s); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("a profile read that fails fails the save: %v", err)
	}
	// With no profile read wired, a named profile cannot be checked, so it is not accepted.
	bare := r.newTrees(nil)
	if _, err := bare.SetSettings(ctx, r.a, s); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	if _, err := bare.SetSettings(ctx, r.a, hubsOnly()); err != nil {
		t.Fatalf("no profile asked, none needed: %v", err)
	}
}

func TestTheProfileNamesOfTheWorkspaceAreListedForThePicker(t *testing.T) {
	r, _ := profileRig(t, &recordingInstalls{})
	names, err := r.trees.FacilityProfiles(context.Background(), r.a)
	if err != nil || len(names) != 2 || names[0] != "Home" || names[1] != "Outpost" {
		t.Fatalf("%v %v", names, err)
	}
	if none, err := r.newTrees(nil).FacilityProfiles(context.Background(), r.a); err != nil || len(none) != 0 {
		t.Fatalf("with no read wired there is nothing to pick: %v %v", none, err)
	}
}

func TestTheInstallCostIsAskedForTheChosenProfileAndForNoneWhenNoneIsChosen(t *testing.T) {
	ins := &recordingInstalls{}
	r, _ := profileRig(t, ins)
	ctx := context.Background()
	if _, err := r.trees.SetSettings(ctx, r.a, hubsOnly()); err != nil {
		t.Fatal(err)
	}
	created, err := r.trees.Create(ctx, r.a, spec(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(ins.jobs) == 0 {
		t.Fatal("nothing was priced: the test proves nothing")
	}
	for _, j := range ins.jobs {
		if j.Profile != "" {
			t.Fatalf("no profile chosen, yet the job names %q", j.Profile)
		}
	}
	ins.jobs = nil
	s := hubsOnly()
	s.FacilityProfile = "Outpost"
	if _, err := r.trees.SetSettings(ctx, r.a, s); err != nil {
		t.Fatal(err)
	}
	if _, err := r.trees.Get(ctx, r.a, created.ID); err != nil {
		t.Fatal(err)
	}
	if len(ins.jobs) == 0 {
		t.Fatal("nothing was priced")
	}
	for _, j := range ins.jobs {
		if j.Profile != "Outpost" {
			t.Fatalf("the job names %q, want the chosen profile", j.Profile)
		}
	}
}
