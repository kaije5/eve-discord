package app

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kindustry "github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	kmarket "github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	inddomain "github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
	invapp "github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

// Compile-time proof that the modules the build tree reads fit the ports planning declared.
var (
	_ planapp.Recipes          = treeRecipes{}
	_ planapp.Materials        = treeMaterials{}
	_ planapp.StockGroups      = treeStock{}
	_ planapp.HubPrices        = treeHubs{}
	_ planapp.Installs         = treeInstalls{}
	_ planapp.FacilityProfiles = treeProfiles{}
	_ planapp.HubCatalog       = treeCatalog{}
)

// treeRecipes gives the tree industry's recipes by product in planning's own shape, so planning
// never imports industry.
type treeRecipes struct{ r *indapp.Recipes }

func (t treeRecipes) RecipesFor(ctx context.Context, ws id.Workspace, types []id.Type) (map[id.Type][]domain.Recipe, error) {
	got, err := t.r.RecipesFor(ctx, ws, types)
	if err != nil {
		return nil, err
	}
	out := make(map[id.Type][]domain.Recipe, len(got))
	for typ, rs := range got {
		for _, r := range rs {
			rec := domain.Recipe{Blueprint: r.BlueprintType, ProductPerRun: r.ProductPerRun, TimeSeconds: r.TimeSeconds}
			for _, m := range r.Materials {
				rec.Materials = append(rec.Materials, domain.Material{TypeID: m.Type, Base: m.Base})
			}
			if r.Owned != nil {
				rec.Owned = &domain.OwnedBlueprint{ME: r.Owned.ME, TE: r.Owned.TE}
			}
			out[typ] = append(out[typ], rec)
		}
	}
	return out, nil
}

// treeMaterials is industry's exact material rule at the blueprint's ME. Facility bonuses are not
// applied: the tree knows no facility. A figure outside industry's range is too large for the tree,
// which refuses it instead of wrapping.
type treeMaterials struct{}

func (treeMaterials) Need(base, runs uint64, me uint8) (uint64, error) {
	n, err := inddomain.MaterialNeed(base, runs, me, nil)
	switch {
	case errors.Is(err, inddomain.ErrOutOfRange), errors.Is(err, inddomain.ErrTooManyRuns):
		return 0, domain.ErrTooLarge
	}
	return n, err
}

// treeStock gives the tree inventory's free stock by type.
type treeStock struct{ s *invapp.Service }

func (t treeStock) FreeByType(ctx context.Context, a actor.Actor, types []id.Type) (map[id.Type][]planapp.FreeGroup, error) {
	got, err := t.s.FreeByType(ctx, a, types)
	if err != nil {
		return nil, err
	}
	return freeGroups(got), nil
}

func freeGroups(in map[id.Type][]invapp.FreeGroup) map[id.Type][]planapp.FreeGroup {
	out := make(map[id.Type][]planapp.FreeGroup, len(in))
	for typ, gs := range in {
		for _, g := range gs {
			out[typ] = append(out[typ], planapp.FreeGroup{Key: g.Key, Free: g.Free})
		}
	}
	return out
}

// treeHubs gives the tree market data's holds and ladders. The report of what was held is for
// market data's own tests; the planner only needs to know it worked.
type treeHubs struct{ h *HubMarkets }

func (t treeHubs) Ladder(ctx context.Context, station uint64, typ id.Type) (kmarket.DepthQuote, error) {
	return t.h.Ladder(ctx, station, typ)
}

func (t treeHubs) HoldTree(ctx context.Context, tree string, hubs []uint64, types []id.Type) error {
	_, err := t.h.HoldTree(ctx, tree, hubs, types)
	return err
}

func (t treeHubs) ReleaseTree(ctx context.Context, tree string) error {
	return t.h.ReleaseTree(ctx, tree)
}

// installEstimator is the part of industry's install-cost read the adapter needs.
type installEstimator interface {
	Estimate(ctx context.Context, ws id.Workspace, req indapp.InstallRequest) (indapp.InstallEstimate, error)
}

// treeInstalls gives the tree industry's install cost of a job under the facility profile the
// workspace chose for its trees (or, with no choice, its only profile), without a plan. Job time
// needs a character's skills: the tree names none, so its figure shows no time rather than a guessed
// one, and the profit finder names the blueprint owner.
type treeInstalls struct{ e installEstimator }

var errNoWorkspace = errors.New("planning: an install cost needs the actor's workspace")

func (t treeInstalls) Install(ctx context.Context, a actor.Actor, j planapp.InstallJob) (planapp.InstallQuote, error) {
	if a.IsZero() {
		return planapp.InstallQuote{}, errNoWorkspace
	}
	est, err := t.e.Estimate(ctx, a.Workspace(), indapp.InstallRequest{
		Blueprint: j.Blueprint, Runs: j.Runs, Profile: j.Profile, Character: j.Character, TE: j.TE})
	if err != nil {
		return planapp.InstallQuote{}, err
	}
	q := planapp.InstallQuote{Stale: est.Stale}
	// Job time needs a character's skills. An unknown time stays absent; its reason is not a cost
	// reason, and the caller (the build tree names none, the profit finder does) decides its words.
	if est.Seconds.IsKnown() {
		q.Seconds = money.Known(est.Seconds.Value)
	}
	if !est.Cost.IsKnown() {
		for _, r := range est.Cost.Reasons {
			q.Reasons = append(q.Reasons, installReason(r.Kind))
		}
		return q, nil
	}
	q.Cost = money.Known(est.Cost.Value)
	return q, nil
}

// installReason says an industry reason in the tree's words. A reason the tree has no word for is
// a missing price: it never reads as a known cost.
func installReason(k kindustry.UnknownKind) domain.Reason {
	switch k {
	case kindustry.NoFacilityProfile:
		return domain.ReasonNoFacilityProfile
	case kindustry.NoCostIndex:
		return domain.ReasonNoCostIndex
	case kindustry.TooLarge:
		return domain.ReasonTooLarge
	}
	return domain.ReasonNoPrice
}

// profileLister is the part of industry's profile store the adapter needs.
type profileLister interface {
	Profiles(ctx context.Context, ws id.Workspace) ([]kindustry.FacilityProfile, error)
}

// treeProfiles gives planning the names of the workspace's facility profiles, nothing else of
// them: the tree only needs to know which name a pilot may choose.
type treeProfiles struct{ p profileLister }

func (t treeProfiles) Names(ctx context.Context, a actor.Actor) ([]string, error) {
	if a.IsZero() {
		return nil, errNoWorkspace
	}
	got, err := t.p.Profiles(ctx, a.Workspace())
	if err != nil {
		return nil, err
	}
	names := make([]string, len(got))
	for i, p := range got {
		names[i] = p.Name
	}
	return names, nil
}
