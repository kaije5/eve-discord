package application

import (
	"context"
	"errors"
	"math/big"
	"time"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
)

// A source is stale when its last sync is older than three times its interval.
const (
	blueprintsStale = 90 * time.Minute
	jobsStale       = 90 * time.Minute
	skillsStale     = 18 * time.Hour
	costStale       = 3 * time.Hour
	recipesStale    = 3 * 24 * time.Hour
)

// FillSettings are the behaviour switches of one deployment.
type FillSettings struct {
	// FormulaCheckedVersion is the formula version the owner has checked against the game; empty
	// until then.
	FormulaCheckedVersion string
}

// FillService fills industry plans from EVE data (L01, ADR 0038). It reads the SDE recipe
// snapshot, public cost data and a character's observations and saves nothing but the adopted
// blueprint. Every figure is either known or carries the reasons it is unknown: a missing input
// never becomes zero.
type FillService struct {
	store    FillStore
	console  *Service
	clock    clock.Clock
	ids      IDs
	settings FillSettings
}

// NewFill returns the service.
func NewFill(store FillStore, console *Service, clk clock.Clock, ids IDs, settings FillSettings) *FillService {
	return &FillService{store: store, console: console, clock: clk, ids: ids, settings: settings}
}

func freshness(src industry.DataSource, now clock.Millis, observed *clock.Millis, synced *clock.Millis, limit time.Duration) industry.DataFreshness {
	stale := synced == nil || int64(now)-int64(*synced) > limit.Milliseconds()
	return industry.DataFreshness{Source: src, ObservedAt: observed, Stale: stale}
}

func level(skills []SkillObs, skill uint32) uint8 {
	for _, s := range skills {
		if s.ID == skill {
			return s.Level
		}
	}
	return 0
}

func toPrice(hundredths *big.Int) (money.Price, bool) {
	if !hundredths.IsInt64() {
		return money.Price{}, false
	}
	p, err := money.NewPrice(hundredths.Int64())
	return p, err == nil
}

// observedFrom says what an observation is: a copy has runs, anything else is an original.
func observedFrom(b BlueprintObs, adopted bool) industry.ObservedBlueprint {
	o := industry.ObservedBlueprint{
		ItemID: b.ItemID, BlueprintType: b.Type, Kind: industry.Original, ME: b.ME, TE: b.TE,
		LocationID: b.LocationID, Adopted: adopted,
	}
	if b.Quantity == -2 {
		o.Kind = industry.Copy
		if b.Runs >= 0 {
			r := uint64(b.Runs)
			o.RunsRemaining = &r
		}
	}
	return o
}

func (f *FillService) blueprintFreshness(ctx context.Context, ws id.Workspace, ch id.Character) (industry.DataFreshness, error) {
	st, ok, err := f.store.ObservationState(ctx, ws, ch, ObsBlueprints)
	if err != nil {
		return industry.DataFreshness{}, err
	}
	var observed, synced *clock.Millis
	if ok {
		observed, synced = st.ObservedAt, &st.SyncedAt
	}
	return freshness(industry.SourceBlueprints, f.clock.Now(), observed, synced, blueprintsStale), nil
}

func (f *FillService) findObserved(ctx context.Context, ws id.Workspace, ch id.Character, item uint64) (BlueprintObs, error) {
	all, err := f.store.BlueprintsOf(ctx, ws, ch)
	if err != nil {
		return BlueprintObs{}, err
	}
	for _, b := range all {
		if b.ItemID == item {
			return b, nil
		}
	}
	return BlueprintObs{}, industry.ErrNotFound
}

func (f *FillService) recipe(ctx context.Context, bt id.Type) (StoredRecipe, string, error) {
	r, release, ok, err := f.store.SDERecipe(ctx, bt)
	if err != nil {
		return StoredRecipe{}, "", err
	}
	if !ok {
		return StoredRecipe{}, "", industry.Invalid("No manufacturing recipe is loaded for this blueprint.")
	}
	return r, "sde:" + release, nil
}

// SaveProfile stores a facility profile by name, replacing one of the same name.
func (f *FillService) SaveProfile(ctx context.Context, ws id.Workspace, p industry.FacilityProfile) error {
	name := trimSpace(p.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > 80 {
		return industry.Invalid("a profile name is 1 to 80 characters")
	}
	if p.JobCostBonusBP > 10_000 || p.FacilityTaxBP > 100_000 || p.SurchargeBP > 100_000 {
		return industry.Invalid("a percentage is out of range")
	}
	for _, list := range [][]uint32{p.MaterialModifiersBP, p.TimeModifiersBP} {
		if len(list) > domain.MaxModifiers {
			return industry.Invalid("a facility reduction is out of range")
		}
		for _, m := range list {
			if m > 10_000 {
				return industry.Invalid("a facility reduction is out of range")
			}
		}
	}
	p.Name = name
	return f.store.SaveProfile(ctx, ws, p)
}

// Profiles lists the workspace's facility profiles by name.
func (f *FillService) Profiles(ctx context.Context, ws id.Workspace) ([]industry.FacilityProfile, error) {
	return f.store.Profiles(ctx, ws)
}

// ObservedBlueprints lists a character's observed blueprints, marking those already adopted.
func (f *FillService) ObservedBlueprints(ctx context.Context, ws id.Workspace, ch id.Character) (industry.ObservedBlueprints, error) {
	adopted, err := f.store.AdoptedItems(ctx, ws, ch)
	if err != nil {
		return industry.ObservedBlueprints{}, err
	}
	all, err := f.store.BlueprintsOf(ctx, ws, ch)
	if err != nil {
		return industry.ObservedBlueprints{}, err
	}
	out := make([]industry.ObservedBlueprint, 0, len(all))
	for _, b := range all {
		out = append(out, observedFrom(b, adopted[b.ItemID]))
	}
	fr, err := f.blueprintFreshness(ctx, ws, ch)
	if err != nil {
		return industry.ObservedBlueprints{}, err
	}
	return industry.ObservedBlueprints{Blueprints: out, Freshness: fr}, nil
}

// Prefill drafts a plan from an observed blueprint. Nothing is saved.
func (f *FillService) Prefill(ctx context.Context, ws id.Workspace, req industry.PrefillRequest) (industry.PlanDraft, error) {
	now := f.clock.Now()
	bp, err := f.findObserved(ctx, ws, req.Character, req.ItemID)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	seen := observedFrom(bp, false)
	if err := domain.ValidateRuns(seen.Kind, seen.RunsRemaining, 0, req.Runs); err != nil {
		return industry.PlanDraft{}, ruleError(err)
	}
	recipe, recipeVersion, err := f.recipe(ctx, bp.Type)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	var profile *industry.FacilityProfile
	if req.Profile != "" {
		p, ok, err := f.store.Profile(ctx, ws, req.Profile)
		if err != nil {
			return industry.PlanDraft{}, err
		}
		if !ok {
			return industry.PlanDraft{}, industry.ErrNotFound
		}
		profile = &p
	}
	var materialMods []uint32
	if profile != nil {
		materialMods = profile.MaterialModifiersBP
	}
	materials := make([]industry.Material, 0, len(recipe.Materials))
	for _, m := range recipe.Materials {
		need, err := domain.MaterialNeed(m.Base, req.Runs, seen.ME, materialMods)
		if err != nil {
			return industry.PlanDraft{}, ruleError(err)
		}
		materials = append(materials, industry.Material{Type: m.Type, Base: need})
	}

	types := make([]id.Type, len(recipe.Materials))
	for i, m := range recipe.Materials {
		types[i] = m.Type
	}
	prices, err := f.store.AdjustedPrices(ctx, types)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	lines := make([]domain.PricedLine, len(recipe.Materials))
	for i, m := range recipe.Materials {
		lines[i] = domain.PricedLine{Base: m.Base, Price: prices[m.Type]}
	}
	eivValue, missing := domain.EIV(lines, req.Runs)
	var eiv industry.Known[money.Price]
	switch {
	case missing != nil:
		reasons := make([]industry.Unknown, len(missing))
		for i, idx := range missing {
			reasons[i] = industry.Unknown{Kind: industry.NoAdjustedPrice, Type: recipe.Materials[idx].Type}
		}
		eiv = industry.Lack[money.Price](reasons...)
	default:
		if p, ok := toPrice(eivValue); ok {
			eiv = industry.Have(p)
		} else {
			eiv = industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge})
		}
	}

	install, err := f.installCost(ctx, profile, eivValue, eiv)
	if err != nil {
		return industry.PlanDraft{}, err
	}

	skills, haveSkills, err := f.store.SkillsOf(ctx, ws, req.Character)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	jobsState, haveJobs, err := f.store.ObservationState(ctx, ws, req.Character, ObsJobs)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	var jobSeconds industry.Known[uint64]
	switch {
	case !haveSkills:
		jobSeconds = industry.Lack[uint64](industry.Unknown{Kind: industry.NoSkills})
	case profile == nil:
		jobSeconds = industry.Lack[uint64](industry.Unknown{Kind: industry.NoFacilityProfile})
	default:
		// The recipe time is for one run; the job takes every requested run.
		secs, ok := uint64(0), false
		if recipe.TimeSeconds == 0 || req.Runs <= ^uint64(0)/recipe.TimeSeconds {
			base := recipe.TimeSeconds * req.Runs
			if s, err := domain.JobSeconds(base, seen.TE, profile.TimeModifiersBP, level(skills, IndustrySkill), level(skills, AdvancedIndustrySkill)); err == nil {
				secs, ok = s, true
			}
		}
		if ok {
			jobSeconds = industry.Have(secs)
		} else {
			jobSeconds = industry.Lack[uint64](industry.Unknown{Kind: industry.TooLarge})
		}
	}
	var freeSlots industry.Known[uint32]
	switch {
	case !haveSkills:
		freeSlots = industry.Lack[uint32](industry.Unknown{Kind: industry.NoSkills})
	case !haveJobs:
		freeSlots = industry.Lack[uint32](industry.Unknown{Kind: industry.NoJobs})
	default:
		total := domain.Slots(level(skills, MassProductionSkill), level(skills, AdvancedMassProductionSkill))
		jobs, err := f.store.JobsOf(ctx, ws, req.Character)
		if err != nil {
			return industry.PlanDraft{}, err
		}
		running := uint32(0)
		for _, j := range jobs {
			if j.ActivityID == ManufacturingActivity {
				running++
			}
		}
		if running > total {
			running = total
		}
		freeSlots = industry.Have(total - running)
	}

	skillsState, haveSkillsState, err := f.store.ObservationState(ctx, ws, req.Character, ObsSkills)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	costState, haveCost, err := f.store.CostState(ctx)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	sde, haveSDE, err := f.store.SDEState(ctx)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	bpFresh, err := f.blueprintFreshness(ctx, ws, req.Character)
	if err != nil {
		return industry.PlanDraft{}, err
	}
	var skillsObserved, skillsSynced, jobsObserved, jobsSynced *clock.Millis
	if haveSkillsState {
		skillsObserved, skillsSynced = skillsState.ObservedAt, &skillsState.SyncedAt
	}
	if haveJobs {
		jobsObserved, jobsSynced = jobsState.ObservedAt, &jobsState.SyncedAt
	}
	var idxObserved, priceObserved, costLoaded, checked *clock.Millis
	if haveCost {
		idxObserved, priceObserved, costLoaded = costState.IndicesObservedAt, costState.PricesObservedAt, &costState.LoadedAt
	}
	if haveSDE {
		checked = &sde.CheckedAt
	}
	fresh := []industry.DataFreshness{
		bpFresh,
		freshness(industry.SourceSkills, now, skillsObserved, skillsSynced, skillsStale),
		freshness(industry.SourceJobs, now, jobsObserved, jobsSynced, jobsStale),
		freshness(industry.SourceCostIndices, now, idxObserved, costLoaded, costStale),
		freshness(industry.SourceAdjustedPrices, now, priceObserved, costLoaded, costStale),
		freshness(industry.SourceRecipes, now, nil, checked, recipesStale),
	}
	formula := industry.FormulaStatusOf(f.settings.FormulaCheckedVersion)
	return industry.PlanDraft{
		BlueprintType: bp.Type, ProductType: recipe.ProductType, Runs: req.Runs, ME: seen.ME, TE: seen.TE,
		FacilityModifiersBP: materialMods, Materials: materials, EIV: eiv, InstallCost: install,
		JobSeconds: jobSeconds, FreeSlots: freeSlots, RecipeVersion: recipeVersion, Freshness: fresh,
		Formula: formula, Label: formula.Label(),
	}, nil
}

// installCost is the install cost, or every reason it is unknown.
func (f *FillService) installCost(ctx context.Context, profile *industry.FacilityProfile, eiv *big.Int, known industry.Known[money.Price]) (industry.Known[money.Price], error) {
	if profile == nil {
		// Without a facility nothing else can be said; the price gaps are still worth naming.
		reasons := []industry.Unknown{{Kind: industry.NoFacilityProfile}}
		reasons = append(reasons, known.Reasons...)
		return industry.Lack[money.Price](reasons...), nil
	}
	index, haveIndex, err := f.store.CostIndex(ctx, profile.SystemID)
	if err != nil {
		return industry.Known[money.Price]{}, err
	}
	var unknown []industry.Unknown
	if !haveIndex {
		unknown = append(unknown, industry.Unknown{Kind: industry.NoCostIndex})
	}
	unknown = append(unknown, known.Reasons...)
	if !haveIndex || eiv == nil {
		return industry.Lack[money.Price](unknown...), nil
	}
	h, err := domain.InstallCost(eiv, domain.CostInputs{
		CostIndexPPB: index, JobCostBonusBP: profile.JobCostBonusBP,
		FacilityTaxBP: profile.FacilityTaxBP, SurchargeBP: profile.SurchargeBP,
	})
	if err != nil {
		return industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge}), nil
	}
	if p, ok := toPrice(new(big.Int).SetUint64(h)); ok {
		return industry.Have(p), nil
	}
	return industry.Lack[money.Price](industry.Unknown{Kind: industry.TooLarge}), nil
}

// AdoptBlueprint turns an observed blueprint into a plan-facing one with its SDE recipe.
func (f *FillService) AdoptBlueprint(ctx context.Context, ws id.Workspace, ch id.Character, item uint64) (industry.BlueprintView, error) {
	bp, err := f.findObserved(ctx, ws, ch, item)
	if err != nil {
		return industry.BlueprintView{}, err
	}
	seen := observedFrom(bp, false)
	recipe, recipeVersion, err := f.recipe(ctx, bp.Type)
	if err != nil {
		return industry.BlueprintView{}, err
	}
	for _, m := range recipe.Materials {
		if m.Base > domain.MaxBaseQuantity {
			return industry.BlueprintView{}, industry.Invalid("A recipe quantity is out of range.")
		}
	}
	bid, err := f.store.AdoptBlueprintRow(ctx, ws, f.ids.Hex(), Adoption{
		Character: ch, ItemID: item, BlueprintType: bp.Type, ProductType: recipe.ProductType,
		ProductPerRun: recipe.ProductPerRun, Kind: seen.Kind, RunsRemaining: seen.RunsRemaining,
		ME: seen.ME, TE: seen.TE, RecipeVersion: recipeVersion, Materials: recipe.Materials,
	}, f.clock.Now())
	if err != nil {
		return industry.BlueprintView{}, err
	}
	row, ok, err := f.console.store.Blueprint(ctx, ws, bid)
	if err != nil {
		return industry.BlueprintView{}, err
	}
	if !ok {
		return industry.BlueprintView{}, industry.ErrNotFound
	}
	return row, nil
}

type characterJobs struct {
	jobs       []JobObs
	observedAt *clock.Millis
	claimed    map[uint64]string
}

type matchedJob struct {
	match industry.PlanJobMatch
	// character and jobID name the matched job when found is set.
	character id.Character
	jobID     uint64
	found     bool
}

// matches pairs each live adopted plan with the observed job it matches, if any. A job another
// plan already installed never matches a second plan.
func (f *FillService) matches(ctx context.Context, ws id.Workspace) ([]matchedJob, error) {
	now := f.clock.Now()
	plans, err := f.store.LiveAdoptedPlans(ctx, ws)
	if err != nil {
		return nil, err
	}
	byCharacter := map[id.Character]*characterJobs{}
	out := make([]matchedJob, 0, len(plans))
	for _, plan := range plans {
		cj, ok := byCharacter[plan.Character]
		if !ok {
			jobs, err := f.store.JobsOf(ctx, ws, plan.Character)
			if err != nil {
				return nil, err
			}
			st, have, err := f.store.ObservationState(ctx, ws, plan.Character, ObsJobs)
			if err != nil {
				return nil, err
			}
			claimed, err := f.store.ClaimedJobs(ctx, ws, plan.Character)
			if err != nil {
				return nil, err
			}
			cj = &characterJobs{jobs: jobs, claimed: claimed}
			if have {
				cj.observedAt = st.ObservedAt
			}
			byCharacter[plan.Character] = cj
		}
		var candidates []JobObs
		for _, j := range cj.jobs {
			if j.ActivityID != ManufacturingActivity || j.BlueprintItemID != plan.ItemID || j.Runs != plan.Runs {
				continue
			}
			if j.Status != "active" && j.Status != "paused" && j.Status != "ready" {
				continue
			}
			if holder, taken := cj.claimed[j.JobID]; taken && holder != plan.PlanID {
				continue
			}
			candidates = append(candidates, j)
		}
		m := matchedJob{match: industry.PlanJobMatch{PlanID: plan.PlanID, Kind: industry.NoJobSeen, ObservedAt: cj.observedAt}}
		if len(candidates) == 1 {
			job := candidates[0]
			m.match.Kind, m.match.EndsAt = industry.JobRunning, job.End
			if job.Status == "ready" || job.End <= now {
				m.match.Kind = industry.JobReadyToDeliver
			}
			m.character, m.jobID, m.found = plan.Character, job.JobID, true
		}
		out = append(out, m)
	}
	return out, nil
}

// Reconcile lists each live adopted plan with the observed job it matches.
func (f *FillService) Reconcile(ctx context.Context, ws id.Workspace) ([]industry.PlanJobMatch, error) {
	all, err := f.matches(ctx, ws)
	if err != nil {
		return nil, err
	}
	out := make([]industry.PlanJobMatch, len(all))
	for i, m := range all {
		out[i] = m.match
	}
	return out, nil
}

// InstallFromJob installs a plan using the end time of the job ESI showed for it. The job is
// claimed first, so it can install only one plan.
func (f *FillService) InstallFromJob(ctx context.Context, ws id.Workspace, planID string, expectedVersion uint64) (industry.PlanView, error) {
	all, err := f.matches(ctx, ws)
	if err != nil {
		return industry.PlanView{}, err
	}
	var found *matchedJob
	for i := range all {
		if all[i].match.PlanID == planID {
			found = &all[i]
			break
		}
	}
	if found == nil || !found.found {
		return industry.PlanView{}, industry.Invalid("No matching job was seen for this plan.")
	}
	ok, err := f.store.ClaimJob(ctx, ws, found.character, found.jobID, planID)
	if err != nil {
		return industry.PlanView{}, err
	}
	if !ok {
		return industry.PlanView{}, industry.Invalid("That job already installed another plan.")
	}
	view, err := f.console.Install(ctx, ws, planID, expectedVersion, found.match.EndsAt)
	if err != nil {
		// Nothing was installed: the job is free for this plan to try again.
		if rerr := f.store.ReleaseJobClaim(context.WithoutCancel(ctx), planID); rerr != nil {
			return industry.PlanView{}, errors.Join(err, rerr)
		}
		return industry.PlanView{}, err
	}
	return view, nil
}
