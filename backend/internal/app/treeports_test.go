package app

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	marketpg "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func TestTheTreeUsesIndustrysMaterialRuleAndItsLimitsBecomeTooLarge(t *testing.T) {
	got, err := treeMaterials{}.Need(100, 1, 10)
	if err != nil || got != 90 {
		t.Fatalf("100 at ME 10 for one run is 90: %d %v", got, err)
	}
	if _, err := (treeMaterials{}).Need(1<<62, 1, 0); !errors.Is(err, domain.ErrTooLarge) {
		t.Fatalf("a base outside industry's range must be too large, not a wrapped number: %v", err)
	}
	if _, err := (treeMaterials{}).Need(5, 1<<40, 0); !errors.Is(err, domain.ErrTooLarge) {
		t.Fatalf("too many runs: %v", err)
	}
}

type recipeSource map[id.Type][]indapp.ProductRecipe

func (s recipeSource) RecipesByProduct(_ context.Context, _ id.Workspace, products []id.Type) (map[id.Type][]indapp.ProductRecipe, error) {
	out := map[id.Type][]indapp.ProductRecipe{}
	for _, p := range products {
		if r, ok := s[p]; ok {
			out[p] = r
		}
	}
	return out, nil
}

func TestIndustrysRecipesReachPlanningWithTheOwnedBlueprint(t *testing.T) {
	src := recipeSource{5000: {{BlueprintType: 9000, ProductType: 5000, ProductPerRun: 2, TimeSeconds: 600,
		Materials: []kindustry.Material{{Type: 34, Base: 7}}, Owned: &indapp.OwnedBlueprint{ME: 8, TE: 6}},
		{BlueprintType: 9001, ProductType: 5000, ProductPerRun: 1, TimeSeconds: 90}}}
	got, err := treeRecipes{indapp.NewRecipes(src)}.RecipesFor(context.Background(), id.Workspace{}, []id.Type{5000, 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[5000]) != 2 {
		t.Fatalf("a type nobody makes is absent: %+v", got)
	}
	r := got[5000][0]
	if r.Blueprint != 9000 || r.ProductPerRun != 2 || r.TimeSeconds != 600 || len(r.Materials) != 1 || r.Materials[0].TypeID != 34 || r.Materials[0].Base != 7 ||
		r.Owned == nil || r.Owned.ME != 8 || r.Owned.TE != 6 {
		t.Fatalf("recipe: %+v", r)
	}
	if got[5000][1].Owned != nil {
		t.Fatal("an unowned blueprint stays unowned")
	}
}

func TestFreeStockGroupsKeepTheirKeyAndUnits(t *testing.T) {
	key := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 60_000_004, TypeID: 34}
	got := freeGroups(map[id.Type][]invapp.FreeGroup{34: {{Key: key, Free: 12}}})
	if len(got[34]) != 1 || got[34][0].Key != key || got[34][0].Free != 12 {
		t.Fatalf("%+v", got)
	}
}

type estimates struct {
	got  indapp.InstallRequest
	est  indapp.InstallEstimate
	err  error
	seen id.Workspace
}

func (e *estimates) Estimate(_ context.Context, ws id.Workspace, req indapp.InstallRequest) (indapp.InstallEstimate, error) {
	e.got, e.seen = req, ws
	return e.est, e.err
}

func TestIndustrysInstallCostReachesPlanningForTheActorsWorkspace(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	price, err := money.NewPrice(101_775)
	if err != nil {
		t.Fatal(err)
	}
	src := &estimates{est: indapp.InstallEstimate{Cost: kindustry.Have(price), Stale: true}}
	q, err := treeInstalls{src}.Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Product: 5000, Runs: 3, ME: 10, TE: 20})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Cost.Get(); !ok || got.Hundredths() != 101_775 || !q.Stale || len(q.Reasons) != 0 {
		t.Fatalf("%+v", q)
	}
	if src.got.Blueprint != 9000 || src.got.Runs != 3 || src.seen != a.Workspace() {
		t.Fatalf("industry was asked %+v for %v", src.got, src.seen)
	}
}

func TestAnUnknownInstallCostKeepsItsReasonsInPlanningsWords(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	src := &estimates{est: indapp.InstallEstimate{Cost: kindustry.Lack[money.Price](
		kindustry.Unknown{Kind: kindustry.NoFacilityProfile}, kindustry.Unknown{Kind: kindustry.NoCostIndex},
		kindustry.Unknown{Kind: kindustry.NoAdjustedPrice, Type: 35}, kindustry.Unknown{Kind: kindustry.TooLarge})}}
	q, err := treeInstalls{src}.Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Runs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Cost.Get(); ok {
		t.Fatal("an unknown cost must stay unknown")
	}
	want := []domain.Reason{domain.ReasonNoFacilityProfile, domain.ReasonNoCostIndex, domain.ReasonNoPrice, domain.ReasonTooLarge}
	if len(q.Reasons) != len(want) {
		t.Fatalf("%v", q.Reasons)
	}
	for i := range want {
		if q.Reasons[i] != want[i] {
			t.Fatalf("%v, want %v", q.Reasons, want)
		}
	}
}

func TestAnInstallReadThatFailsFailsTheCall(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	down := errors.New("down")
	if _, err := (treeInstalls{&estimates{err: down}}).Install(context.Background(), a, planapp.InstallJob{}); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	if _, err := (treeInstalls{&estimates{}}).Install(context.Background(), actor.Actor{}, planapp.InstallJob{}); err == nil {
		t.Fatal("no workspace, no estimate")
	}
}

type stationSearch struct {
	hits  []marketpg.Hit
	err   error
	asked string
	limit int
}

func (s *stationSearch) SearchStations(_ context.Context, text string, limit int) ([]marketpg.Hit, error) {
	s.asked, s.limit = text, limit
	return s.hits, s.err
}

func TestTheCatalogSearchReachesPlanningAsStationHits(t *testing.T) {
	src := &stationSearch{hits: []marketpg.Hit{{ID: 60003760, Name: "Jita IV - Moon 4 - Caldari Navy Assembly Plant"}}}
	got, err := treeCatalog{src}.FindStations(context.Background(), "Jita IV - Moon 4")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != 60003760 || got[0].Name != "Jita IV - Moon 4 - Caldari Navy Assembly Plant" {
		t.Fatalf("%+v", got)
	}
	if src.asked != "Jita IV - Moon 4" || src.limit < 5 {
		t.Fatalf("asked %q limit %d: more than one station could start with the name", src.asked, src.limit)
	}
	down := errors.New("down")
	if _, err := (treeCatalog{&stationSearch{err: down}}).FindStations(context.Background(), "x"); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
}

func TestTheChosenFacilityProfileReachesIndustry(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	src := &estimates{}
	if _, err := (treeInstalls{src}).Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Runs: 1, Profile: "Home"}); err != nil {
		t.Fatal(err)
	}
	if src.got.Profile != "Home" {
		t.Fatalf("industry was asked for profile %q", src.got.Profile)
	}
	if _, err := (treeInstalls{src}).Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Runs: 1}); err != nil || src.got.Profile != "" {
		t.Fatalf("no profile chosen must reach industry as none: %q %v", src.got.Profile, err)
	}
}

type profileList struct {
	got  id.Workspace
	list []kindustry.FacilityProfile
	err  error
}

func (p *profileList) Profiles(_ context.Context, ws id.Workspace) ([]kindustry.FacilityProfile, error) {
	p.got = ws
	return p.list, p.err
}

func TestFacilityProfileNamesComeFromIndustryForTheActorsWorkspace(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	src := &profileList{list: []kindustry.FacilityProfile{{Name: "Home", SystemID: 1, FacilityTaxBP: 5}, {Name: "Outpost"}}}
	names, err := treeProfiles{src}.Names(context.Background(), a)
	if err != nil || len(names) != 2 || names[0] != "Home" || names[1] != "Outpost" || src.got != a.Workspace() {
		t.Fatalf("%v %v (asked for %v)", names, err, src.got)
	}
	down := errors.New("down")
	if _, err := (treeProfiles{&profileList{err: down}}).Names(context.Background(), a); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	if _, err := (treeProfiles{src}).Names(context.Background(), actor.Actor{}); err == nil {
		t.Fatal("no workspace, no names")
	}
}
