//! Port and shared types for filling industry plans from EVE data (L01, ADR 0038). The `industry`
//! module owns the data; the web layer (L02) and other modules reach it through these types.
//! Every figure that comes from a formula carries a [`FormulaStatus`]. Unknown is a value, never
//! zero.

use futures_util::future::BoxFuture;

use crate::{
    BlueprintKind, BlueprintView, EveCharacterId, IndustryError, Isk, PlanView, TypeId, UnixMillis,
    WorkspaceId,
};

/// Names the install-cost, job-time and fee formulas. A formula change bumps it, which brings the
/// "not yet checked" label back until the owner records a new comparison.
pub const FORMULA_VERSION: &str = "l01-1";
/// The text shown beside every material and install-cost figure until the owner's comparison.
pub const FORMULA_UNCHECKED_LABEL: &str = "formula not yet checked in game";

/// Whether the owner has compared this formula version with the in-game install dialog.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FormulaStatus {
    NotYetChecked,
    Checked,
}

impl FormulaStatus {
    /// `Checked` only when the configured version equals [`FORMULA_VERSION`] exactly.
    #[must_use]
    pub fn from_checked_version(configured: &str) -> Self {
        if configured == FORMULA_VERSION {
            Self::Checked
        } else {
            Self::NotYetChecked
        }
    }

    /// The label to show, `None` once the formulas are checked.
    #[must_use]
    pub fn label(self) -> Option<&'static str> {
        match self {
            Self::NotYetChecked => Some(FORMULA_UNCHECKED_LABEL),
            Self::Checked => None,
        }
    }
}

/// Why a figure is unknown.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Unknown {
    /// No cost index for the profile's system (not collected yet, or the system has none).
    NoCostIndex,
    /// No adjusted price for this material.
    NoAdjustedPrice(TypeId),
    NoFacilityProfile,
    /// Skills have not been synced for the character.
    NoSkills,
    /// Industry jobs have not been synced for the character.
    NoJobs,
    /// The value is too large to compute.
    TooLarge,
}

/// A figure or the reasons it is unknown.
pub type Known<T> = Result<T, Vec<Unknown>>;

/// What the pilot enters once about a facility, read from the in-game install dialog.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FacilityProfile {
    pub name: String,
    pub system_id: u32,
    /// Facility tax on the estimated item value, basis points of one percent.
    pub facility_tax_bp: u32,
    /// The facility's job-cost reduction, basis points (0 to 10,000).
    pub job_cost_bonus_bp: u32,
    /// Any surcharge on the estimated item value, basis points.
    pub surcharge_bp: u32,
    /// Structure and rig material reductions, each on its own (at most four).
    pub material_modifiers_bp: Vec<u32>,
    /// Structure and rig time reductions, each on its own (at most four).
    pub time_modifiers_bp: Vec<u32>,
    pub is_npc_station: bool,
}

/// One blueprint a character holds, as ESI last reported it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObservedBlueprint {
    pub item_id: u64,
    pub blueprint_type_id: TypeId,
    pub kind: BlueprintKind,
    /// Runs left on a copy; `None` for an original.
    pub runs_remaining: Option<u64>,
    pub me_level: u8,
    pub te_level: u8,
    pub location_id: u64,
    /// True when this blueprint is already adopted into a plan-facing blueprint.
    pub adopted: bool,
}

/// Where a figure's data came from and how old it is.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct DataFreshness {
    pub source: DataSource,
    /// When EVE generated the data; `None` if the source never said.
    pub observed_at: Option<UnixMillis>,
    /// Older than three times the source's sync interval, or never loaded.
    pub stale: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DataSource {
    Blueprints,
    Jobs,
    Skills,
    CostIndices,
    AdjustedPrices,
    Recipes,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObservedBlueprints {
    pub blueprints: Vec<ObservedBlueprint>,
    pub freshness: DataFreshness,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PrefillRequest {
    pub character: EveCharacterId,
    /// The blueprint's item id as ESI reports it.
    pub item_id: u64,
    pub runs: u64,
    /// The facility profile to use, by name. `None` leaves cost and time unknown.
    pub profile: Option<String>,
}

/// A plan the pilot has not created yet, filled in from EVE data. Nothing here is saved.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanDraft {
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub runs: u64,
    pub me_level: u8,
    pub te_level: u8,
    /// The facility material reductions the quantities used. Empty when no profile was chosen:
    /// then only ME was applied.
    pub facility_modifiers_bp: Vec<u32>,
    /// Quantity needed of each material for `runs` runs, by the same rule as a saved plan.
    pub materials: Vec<(TypeId, u64)>,
    /// Estimated item value.
    pub eiv: Known<Isk>,
    pub install_cost: Known<Isk>,
    /// Job time in seconds with TE, facility and skill reductions.
    pub job_seconds: Known<u64>,
    /// Manufacturing jobs the character can still start.
    pub free_slots: Known<u32>,
    pub recipe_version: String,
    pub freshness: Vec<DataFreshness>,
    pub formula: FormulaStatus,
    /// `Some` while `formula` is `NotYetChecked`.
    pub label: Option<&'static str>,
}

/// How a plan relates to the jobs ESI reported for its blueprint.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum JobMatch {
    /// A manufacturing job for this blueprint and run count is running.
    Running { ends_at: UnixMillis },
    /// The job's end time passed (or ESI says `ready`): finished, not delivered, not stock.
    ReadyToDeliver { ends_at: UnixMillis },
    /// No single matching job was seen.
    NoJobSeen,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanJobMatch {
    pub plan_id: String,
    pub matched: JobMatch,
    /// When the job list was observed; `None` if never.
    pub observed_at: Option<UnixMillis>,
}

/// What the web layer calls to fill plans from EVE data. Every method takes the workspace of the
/// signed-in session.
pub trait IndustryFill: Send + Sync {
    fn save_profile<'a>(
        &'a self,
        w: &'a WorkspaceId,
        profile: FacilityProfile,
    ) -> BoxFuture<'a, Result<(), IndustryError>>;
    fn profiles<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<FacilityProfile>, IndustryError>>;
    fn observed_blueprints<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<ObservedBlueprints, IndustryError>>;
    /// Computes a draft; saves nothing.
    fn prefill<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: PrefillRequest,
    ) -> BoxFuture<'a, Result<PlanDraft, IndustryError>>;
    /// Creates, or refreshes when it is in no live plan, the plan-facing blueprint for an
    /// observed one, using the SDE recipe. Never touches a blueprint held by a live plan.
    fn adopt_blueprint<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
        item_id: u64,
    ) -> BoxFuture<'a, Result<BlueprintView, IndustryError>>;
    /// Compares every live plan with the observed jobs. A read: nothing changes.
    fn reconcile<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<PlanJobMatch>, IndustryError>>;
    /// Marks a reserved plan installed using the end time of its observed job. Refused when no
    /// single matching job was seen.
    fn install_from_job<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn label_shows_until_the_exact_version_is_configured() {
        assert_eq!(
            FormulaStatus::from_checked_version(""),
            FormulaStatus::NotYetChecked
        );
        assert_eq!(
            FormulaStatus::from_checked_version("l01-0"),
            FormulaStatus::NotYetChecked
        );
        assert_eq!(
            FormulaStatus::from_checked_version(FORMULA_VERSION),
            FormulaStatus::Checked
        );
        assert_eq!(
            FormulaStatus::NotYetChecked.label(),
            Some("formula not yet checked in game")
        );
        assert_eq!(FormulaStatus::Checked.label(), None);
    }
}
