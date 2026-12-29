package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

// Skill ids and the manufacturing activity (ESI), used to read a character's observations.
const (
	IndustrySkill               uint32 = 3380
	AdvancedIndustrySkill       uint32 = 3388
	MassProductionSkill         uint32 = 3387
	AdvancedMassProductionSkill uint32 = 24625
	// ManufacturingActivity is ESI's activity id for manufacturing.
	ManufacturingActivity uint32 = 1
)

// Row caps of one character's observations.
const (
	MaxBlueprints = 20_000
	MaxJobs       = 5_000
	MaxSkills     = 2_000
	MaxStandings  = 10_000
	// MaxProfiles is how many facility profiles one workspace can keep.
	MaxProfiles = 20
)

// BlueprintObs is one blueprint a character owns, as ESI reported it. Quantity is ESI's: -1 an
// original, -2 a copy, positive a stack of fresh originals. Runs is -1 for an original.
type BlueprintObs struct {
	ItemID       uint64
	Type         id.Type
	LocationID   uint64
	LocationFlag string
	Quantity     int64
	Runs         int64
	ME, TE       uint8
}

// JobObs is one live industry job. BlueprintItemID is the same number as BlueprintObs.ItemID.
type JobObs struct {
	JobID           uint64
	ActivityID      uint32
	BlueprintItemID uint64
	BlueprintType   id.Type
	ProductType     *id.Type
	Runs            uint64
	FacilityID      uint64
	// Status is ESI's (active, paused, ready, ...), kept as sent.
	Status     string
	Start, End clock.Millis
}

// SkillObs is a trained skill with the level in effect.
type SkillObs struct {
	ID    uint32
	Level uint8
}

// StandingObs is a standing toward a faction, NPC corporation or agent in thousandths (5.5 is 5500).
type StandingObs struct {
	FromID        uint64
	FromType      string
	StandingMilli int32
}

// CostIndex is a system's manufacturing cost index in parts per billion (0.0357 is 35,700,000).
type CostIndex struct {
	SystemID         uint32
	ManufacturingPPB uint64
}

// Price is CCP's adjusted price of a type in ISK hundredths. Nil is unknown, never zero.
type Price struct {
	Type     id.Type
	Adjusted *uint64
}

// SDERecipe is one manufacturing recipe of the static data export.
type SDERecipe struct {
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	TimeSeconds   uint64
	Materials     []industry.Material
}

// SDEBlueprints is the recipe table of one SDE release.
type SDEBlueprints struct {
	ReleaseID    string
	TableVersion string
	Recipes      []SDERecipe
	// Skipped counts rows that were not a usable manufacturing recipe.
	Skipped int
}

// Fetched is a list read from ESI with its cache times. ObservedAt is when ESI generated the list;
// Expires when it may change. SkippedInvalid counts rows that could not be read.
type Fetched[T any] struct {
	Rows           []T
	ObservedAt     *clock.Millis
	Expires        *clock.Millis
	SkippedInvalid int
}

// IndustryAPI reads a character's blueprints and live jobs. The ESI adapter implements it; the
// bearer token never appears in an error.
type IndustryAPI interface {
	Blueprints(ctx context.Context, ch id.Character, token secret.Secret) (Fetched[BlueprintObs], error)
	Jobs(ctx context.Context, ch id.Character, token secret.Secret) (Fetched[JobObs], error)
}

// SkillsAPI reads a character's skills and standings.
type SkillsAPI interface {
	Skills(ctx context.Context, ch id.Character, token secret.Secret) (Fetched[SkillObs], error)
	Standings(ctx context.Context, ch id.Character, token secret.Secret) (Fetched[StandingObs], error)
}

// RecipeFeed is where SDE recipes come from.
type RecipeFeed interface {
	// Version is the release id and the blueprints table version; ok is false when the release has
	// no such table.
	Version(ctx context.Context) (release, table string, ok bool, err error)
	Fetch(ctx context.Context) (SDEBlueprints, error)
}

// CostFeed is where the public cost data comes from: one request each, for everyone.
type CostFeed interface {
	Systems(ctx context.Context) (Fetched[CostIndex], error)
	Prices(ctx context.Context) (Fetched[Price], error)
}

// Guard says whether a character may still be synced for a feature. It is checked right before
// the commit, so a grant revoked while ESI was being read does not bring its data back.
type Guard interface {
	Connected(ctx context.Context, ws id.Workspace, ch id.Character, feature string) (bool, error)
}

// ObsSource is which list an observation is.
type ObsSource uint8

const (
	ObsBlueprints ObsSource = iota + 1
	ObsJobs
	ObsSkills
	ObsStandings
)

// String is the stored text.
func (s ObsSource) String() string {
	switch s {
	case ObsBlueprints:
		return "blueprints"
	case ObsJobs:
		return "jobs"
	case ObsSkills:
		return "skills"
	case ObsStandings:
		return "standings"
	}
	return "invalid"
}

// Observed is a replacement list with the time ESI generated it.
type Observed[T any] struct {
	ObservedAt *clock.Millis
	Rows       []T
}

// SDEState is the loaded recipe snapshot.
type SDEState struct {
	ReleaseID    string
	TableVersion string
	LoadedAt     clock.Millis
	// CheckedAt is the last time a check confirmed TableVersion is the current one.
	CheckedAt clock.Millis
}

// StoredRecipe is a recipe read back.
type StoredRecipe struct {
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	TimeSeconds   uint64
	Materials     []industry.Material
}

// CostState says when the shared cost data was loaded.
type CostState struct {
	IndicesObservedAt, PricesObservedAt *clock.Millis
	LoadedAt                            clock.Millis
}

// ObsState says when a list of a character was observed and synced.
type ObsState struct {
	ObservedAt *clock.Millis
	SyncedAt   clock.Millis
	Rows       uint64
}

// Adoption is what adopting writes: the plan-facing blueprint made from one observation and one
// recipe.
type Adoption struct {
	Character     id.Character
	ItemID        uint64
	BlueprintType id.Type
	ProductType   id.Type
	ProductPerRun uint64
	Kind          industry.BlueprintKind
	RunsRemaining *uint64
	ME, TE        uint8
	RecipeVersion string
	Materials     []industry.Material
}

// LiveAdoptedPlan is a reserved or installed plan whose blueprint was adopted from an observation.
type LiveAdoptedPlan struct {
	PlanID    string
	Runs      uint64
	Character id.Character
	ItemID    uint64
}

// FillStore is the persistence of the shared reference data, a character's observations and the
// facility profiles. Observations are replaced whole in one transaction after the rows are
// checked, so a failed sync leaves the previous set.
type FillStore interface {
	// ReplaceSDERecipes replaces the snapshot unless tableVersion is already loaded; true when it
	// replaced. A material listed twice in one recipe has its quantities added.
	ReplaceSDERecipes(ctx context.Context, release, tableVersion string, recipes []SDERecipe, now clock.Millis) (bool, error)
	SDEState(ctx context.Context) (SDEState, bool, error)
	// ConfirmSDEVersion records that a check found tableVersion still current. A check of an older
	// version changes nothing.
	ConfirmSDEVersion(ctx context.Context, tableVersion string, now clock.Millis) error
	// SDERecipe returns a recipe with its release, read from one snapshot.
	SDERecipe(ctx context.Context, blueprintType id.Type) (StoredRecipe, string, bool, error)

	ReplaceCostData(ctx context.Context, indices []CostIndex, prices []Price, indicesObservedAt, pricesObservedAt *clock.Millis, now clock.Millis) error
	CostState(ctx context.Context) (CostState, bool, error)
	CostIndex(ctx context.Context, system uint32) (uint64, bool, error)
	// AdjustedPrices: a type ESI never listed is absent; one listed without a price maps to nil.
	AdjustedPrices(ctx context.Context, types []id.Type) (map[id.Type]*uint64, error)

	ReplaceBlueprints(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows Observed[BlueprintObs]) error
	ReplaceJobs(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows Observed[JobObs]) error
	ReplaceSkills(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows Observed[SkillObs]) error
	ReplaceStandings(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows Observed[StandingObs]) error
	// ReplaceIndustry replaces blueprints and jobs in one transaction.
	ReplaceIndustry(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, bp Observed[BlueprintObs], jobs Observed[JobObs]) error
	// ReplaceSkillsAndStandings replaces skills and standings in one transaction.
	ReplaceSkillsAndStandings(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, skills Observed[SkillObs], standings Observed[StandingObs]) error

	ObservationState(ctx context.Context, ws id.Workspace, ch id.Character, src ObsSource) (ObsState, bool, error)
	BlueprintsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]BlueprintObs, error)
	JobsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]JobObs, error)
	// SkillsOf is nil, false when skills were never synced for the character; a skill the
	// character lacks is absent, which is not the same as not synced.
	SkillsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]SkillObs, bool, error)
	StandingsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]StandingObs, error)
	// PurgeCharacterSources removes what was observed for one character, for the given lists only.
	PurgeCharacterSources(ctx context.Context, ws id.Workspace, ch id.Character, sources []ObsSource) (uint64, error)

	SaveProfile(ctx context.Context, ws id.Workspace, p industry.FacilityProfile) error
	Profiles(ctx context.Context, ws id.Workspace) ([]industry.FacilityProfile, error)
	Profile(ctx context.Context, ws id.Workspace, name string) (industry.FacilityProfile, bool, error)

	// AdoptBlueprintRow creates the blueprint for an observation, or refreshes it when no live plan
	// holds it. It returns its id either way.
	AdoptBlueprintRow(ctx context.Context, ws id.Workspace, newID string, a Adoption, now clock.Millis) (string, error)
	AdoptedItems(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]bool, error)
	LiveAdoptedPlans(ctx context.Context, ws id.Workspace) ([]LiveAdoptedPlan, error)
	// ClaimedJobs says which plan each of a character's jobs already installed.
	ClaimedJobs(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]string, error)
	// ClaimJob gives a job to a plan. False when another plan already holds it; the same plan
	// asking again keeps it.
	ClaimJob(ctx context.Context, ws id.Workspace, ch id.Character, jobID uint64, planID string) (bool, error)
	ReleaseJobClaim(ctx context.Context, planID string) error

	// EraseWorkspace deletes every industry row of the workspace and returns how many.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
	// PurgeRemovedCharacter handles a removed character: pending and reserved plans of its stock
	// are cancelled (their inputs count as settled), owner and source links are dropped and its
	// observations deleted. An installed job is a fact in the game and stays.
	PurgeRemovedCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error
}
