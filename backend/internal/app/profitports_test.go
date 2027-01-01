package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

// L04 T3: industry's candidate, fee and job-time reads reach planning in planning's own shape.

type ownedSource struct {
	rows []indapp.OwnedRow
	got  id.Workspace
	lim  int
	err  error
}

func (s *ownedSource) OwnedCandidates(_ context.Context, ws id.Workspace, limit int) ([]indapp.OwnedRow, error) {
	s.got, s.lim = ws, limit
	return s.rows, s.err
}

func TestOwnedBlueprintsReachPlanningAsCandidatesWithTheirOwnMEAndTE(t *testing.T) {
	ws := actors.For(t, "0123456789abcdef0123456789abcdef").Workspace()
	at := clock.Millis(1_800_000_000_000)
	three := uint64(3)
	src := &ownedSource{rows: []indapp.OwnedRow{
		{Character: id.NewCharacter(7), ItemID: 70, BlueprintType: 9000, ProductType: 5000, ProductPerRun: 2, BaseSeconds: 600,
			Materials: []kindustry.Material{{Type: 34, Base: 7}, {Type: 35, Base: 1}}, Kind: kindustry.Original, ME: 10, TE: 20,
			ObservedAt: &at, SyncedAt: &at},
		{Character: id.NewCharacter(8), ItemID: 80, BlueprintType: 9001, ProductType: 5001, ProductPerRun: 1, BaseSeconds: 60,
			Materials: []kindustry.Material{{Type: 34, Base: 2}}, Kind: kindustry.Copy, ME: 2, TE: 4, RunsRemaining: &three, CommittedRuns: 1,
			ObservedAt: &at, SyncedAt: &at},
	}}
	clk := clock.NewManual(at)
	clk.Advance(2 * time.Hour) // past the 90 minute limit of a blueprint list
	port := profitRecipes{c: indapp.NewCandidates(src, clk)}
	got, err := port.Candidates(context.Background(), ws, 50)
	if err != nil {
		t.Fatal(err)
	}
	if src.got != ws || src.lim != 50 {
		t.Fatalf("industry was asked %v with limit %d", src.got, src.lim)
	}
	want := []planapp.Candidate{
		{Character: id.NewCharacter(7), ItemID: 70, Product: 5000, Unlimited: true, Stale: true,
			Recipe: domain.Recipe{Blueprint: 9000, ProductPerRun: 2, TimeSeconds: 600,
				Materials: []domain.Material{{TypeID: 34, Base: 7}, {TypeID: 35, Base: 1}}, Owned: &domain.OwnedBlueprint{ME: 10, TE: 20}}},
		{Character: id.NewCharacter(8), ItemID: 80, Product: 5001, RunsLeft: 3, CommittedRuns: 1, Stale: true,
			Recipe: domain.Recipe{Blueprint: 9001, ProductPerRun: 1, TimeSeconds: 60,
				Materials: []domain.Material{{TypeID: 34, Base: 2}}, Owned: &domain.OwnedBlueprint{ME: 2, TE: 4}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestAFreshBlueprintListIsNotStale(t *testing.T) {
	at := clock.Millis(1_800_000_000_000)
	src := &ownedSource{rows: []indapp.OwnedRow{{Character: id.NewCharacter(7), ItemID: 70, BlueprintType: 9000, ProductType: 5000,
		ProductPerRun: 1, Kind: kindustry.Original, ObservedAt: &at, SyncedAt: &at}}}
	got, err := profitRecipes{c: indapp.NewCandidates(src, clock.NewManual(at))}.Candidates(context.Background(), id.Workspace{}, 1)
	if err != nil || len(got) != 1 || got[0].Stale {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestACandidateReadThatFailsFailsTheCall(t *testing.T) {
	down := errors.New("down")
	port := profitRecipes{c: indapp.NewCandidates(&ownedSource{err: down}, clock.NewManual(0))}
	if _, err := port.Candidates(context.Background(), id.Workspace{}, 10); !errors.Is(err, down) {
		t.Fatalf("a failed read must not look like no blueprints: %v", err)
	}
}

func TestWatchlistRecipesComeFromTheSameRecipeRead(t *testing.T) {
	src := recipeSource{5000: {{BlueprintType: 9000, ProductType: 5000, ProductPerRun: 2, TimeSeconds: 600,
		Materials: []kindustry.Material{{Type: 34, Base: 7}}, Owned: &indapp.OwnedBlueprint{ME: 8, TE: 6}},
		{BlueprintType: 9001, ProductType: 5000, ProductPerRun: 1, TimeSeconds: 90}}}
	port := profitRecipes{r: treeRecipes{indapp.NewRecipes(src)}}
	got, err := port.ForProducts(context.Background(), id.Workspace{}, []id.Type{5000, 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[5000]) != 2 || got[5000][0].Owned == nil || got[5000][1].Owned != nil {
		t.Fatalf("%+v", got)
	}
}

type feeSource struct {
	fees kindustry.CharacterFees
	err  error
	ws   id.Workspace
	ch   id.Character
}

func (f *feeSource) Rates(_ context.Context, ws id.Workspace, ch id.Character) (kindustry.CharacterFees, error) {
	f.ws, f.ch = ws, ch
	return f.fees, f.err
}

func TestKnownFeeRatesReachPlanningInBasisPoints(t *testing.T) {
	ws := actors.For(t, "0123456789abcdef0123456789abcdef").Workspace()
	src := &feeSource{fees: kindustry.CharacterFees{
		Rates:     kindustry.Have(kindustry.FeeRates{SalesTaxBP: 448, BrokerFeeBP: 210}),
		Freshness: kindustry.DataFreshness{Source: kindustry.SourceSkills},
	}}
	got, err := profitSelling{src}.Rates(context.Background(), ws, id.NewCharacter(7))
	if err != nil {
		t.Fatal(err)
	}
	if want := (planapp.FeeRates{Known: true, SalesTaxBP: 448, BrokerFeeBP: 210}); got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if src.ws != ws || src.ch != id.NewCharacter(7) {
		t.Fatalf("industry was asked %v %v", src.ws, src.ch)
	}
}

func TestUnknownFeeRatesNameTheirReasonAndNeverCarryARate(t *testing.T) {
	for _, c := range []struct {
		kind kindustry.UnknownKind
		want planapp.FeeUnknown
	}{
		{kindustry.NoSkills, planapp.FeeNoSkills},
		{kindustry.StaleSkills, planapp.FeeStaleSkills},
	} {
		src := &feeSource{fees: kindustry.CharacterFees{
			Rates:     kindustry.Lack[kindustry.FeeRates](kindustry.Unknown{Kind: c.kind}),
			Freshness: kindustry.DataFreshness{Source: kindustry.SourceSkills, Stale: true},
		}}
		got, err := profitSelling{src}.Rates(context.Background(), id.Workspace{}, id.NewCharacter(7))
		if err != nil {
			t.Fatal(err)
		}
		if got.Known || got.SalesTaxBP != 0 || got.BrokerFeeBP != 0 || got.Reason != c.want || !got.Stale {
			t.Fatalf("%v: %+v", c.kind, got)
		}
	}
}

func TestAFeeReadThatFailsFailsTheCall(t *testing.T) {
	down := errors.New("down")
	if _, err := (profitSelling{&feeSource{err: down}}).Rates(context.Background(), id.Workspace{}, id.NewCharacter(1)); !errors.Is(err, down) {
		t.Fatalf("a failed read must not look like unknown skills: %v", err)
	}
}

func TestTheCharacterAndTEReachIndustryAndTheSecondsComeBack(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	price, err := money.NewPrice(101_775)
	if err != nil {
		t.Fatal(err)
	}
	src := &estimates{est: indapp.InstallEstimate{Cost: kindustry.Have(price), Seconds: kindustry.Have(uint64(3878))}}
	q, err := treeInstalls{src}.Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Product: 5000, Runs: 3, ME: 10, TE: 20, Character: id.NewCharacter(7)})
	if err != nil {
		t.Fatal(err)
	}
	if secs, ok := q.Seconds.Get(); !ok || secs != 3878 {
		t.Fatalf("seconds %+v", q.Seconds)
	}
	if cost, ok := q.Cost.Get(); !ok || cost.Hundredths() != 101_775 {
		t.Fatalf("the cost must be unchanged: %+v", q.Cost)
	}
	if src.got.Character != id.NewCharacter(7) || src.got.TE != 20 {
		t.Fatalf("industry was asked %+v", src.got)
	}
}

func TestUnknownSecondsStayAbsentNeverZero(t *testing.T) {
	a := actors.For(t, "0123456789abcdef0123456789abcdef")
	price, err := money.NewPrice(500)
	if err != nil {
		t.Fatal(err)
	}
	src := &estimates{est: indapp.InstallEstimate{Cost: kindustry.Have(price),
		Seconds: kindustry.Lack[uint64](kindustry.Unknown{Kind: kindustry.NoSkills})}}
	q, err := treeInstalls{src}.Install(context.Background(), a, planapp.InstallJob{Blueprint: 9000, Runs: 1, Character: id.NewCharacter(7)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Seconds.Get(); ok {
		t.Fatalf("unknown seconds must stay unknown: %+v", q.Seconds)
	}
	if _, ok := q.Cost.Get(); !ok {
		t.Fatal("an unknown time must not hide a known cost")
	}
}
