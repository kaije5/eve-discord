//! Ports and shared types for manufacturing plans (P07). The `industry` module owns blueprints,
//! plans and job state; other modules and the web layer reach it only through these types.

use futures_util::future::BoxFuture;

use crate::{EveCharacterId, Isk, StockSource, TypeId, UnixMillis, WorkspaceId};

/// An original has unlimited runs; a copy has a finite number left.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BlueprintKind {
    Original,
    Copy,
}

/// A blueprint the pilot holds, with the recipe the plan will use. Entered by hand until ESI sync
/// exists; `recipe_version` names where the recipe came from (for example an SDE build).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewBlueprint {
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub kind: BlueprintKind,
    /// `Some` exactly for a copy.
    pub runs_remaining: Option<u64>,
    /// Material efficiency level, 0 to 10.
    pub me_level: u8,
    /// Time efficiency level, 0 to 20. Stored for the pilot's reference; not used for quantities.
    pub te_level: u8,
    pub owner: Option<EveCharacterId>,
    pub recipe_version: String,
    /// Base quantity per run for each material, before any reduction.
    pub materials: Vec<(TypeId, u64)>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BlueprintView {
    pub id: String,
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub kind: BlueprintKind,
    pub runs_remaining: Option<u64>,
    /// Runs held by active plans; a copy can only start `runs_remaining - committed_runs` more.
    pub committed_runs: u64,
    pub me_level: u8,
    pub te_level: u8,
    pub owner: Option<EveCharacterId>,
    pub recipe_version: String,
    pub materials: Vec<(TypeId, u64)>,
}

/// A request to plan one manufacturing job.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewPlan {
    pub blueprint_id: String,
    pub name: String,
    pub runs: u64,
    /// Facility and rig reductions in basis points of one percent (1.0% = 100). Each is applied
    /// on its own: the in-game preview multiplies them, it does not add them.
    pub facility_modifiers_bp: Vec<u32>,
    /// `None` is unknown. Unknown is never shown as zero.
    pub install_fee: Option<Isk>,
    /// Where the inputs are: a character's assets or manual stock, at one location.
    pub source: StockSource,
    pub location_id: u64,
}

/// What a plan looks like to the pilot. `Finished` is a job whose end time passed and whose output
/// was not delivered yet: that output is not stock.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum JobStatus {
    Reserved,
    Running,
    Finished,
    Delivered,
    Cancelled,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanInputView {
    pub type_id: TypeId,
    pub quantity: u64,
    pub reservation_held: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanView {
    pub id: String,
    pub name: String,
    pub blueprint_id: String,
    pub product_type_id: TypeId,
    pub runs: u64,
    /// The facility and rig reductions the quantities were computed with.
    pub facility_modifiers_bp: Vec<u32>,
    pub inputs: Vec<PlanInputView>,
    pub status: JobStatus,
    pub ends_at: Option<UnixMillis>,
    pub install_fee: Option<Isk>,
    /// Output the plan expects: runs times product per run.
    pub expected_output: u64,
    /// `Some` only after delivery. Finished but undelivered output is never counted here.
    pub delivered_output: Option<u64>,
    pub version: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IndustryOverview {
    pub blueprints: Vec<BlueprintView>,
    pub plans: Vec<PlanView>,
    /// False while new plans are frozen. Existing plans keep working.
    pub plans_enabled: bool,
}

/// One input short of the plan: how many are needed and how many are free.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ShortfallLine {
    pub type_id: TypeId,
    pub needed: u64,
    pub available: u64,
}

/// An industry failure. `Invalid` text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum IndustryError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    #[error("the entry changed, is already in use or is in the wrong state")]
    Conflict,
    #[error("new plans are frozen")]
    Frozen,
    #[error("not enough free stock for this plan")]
    Shortfall(Vec<ShortfallLine>),
    #[error("industry is unavailable")]
    Unavailable,
}

/// One line the pilot read from the in-game install dialog.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PreviewLine {
    pub type_id: TypeId,
    pub in_game: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PreviewDiff {
    Match {
        type_id: TypeId,
        quantity: u64,
    },
    Differs {
        type_id: TypeId,
        ours: u64,
        in_game: u64,
    },
    /// Our plan needs it; the pilot did not list it.
    NotInPreview {
        type_id: TypeId,
        ours: u64,
    },
    /// The pilot listed it; our plan does not use it.
    NotInPlan {
        type_id: TypeId,
        in_game: u64,
    },
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait IndustryConsole: Send + Sync {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<IndustryOverview, IndustryError>>;
    fn add_blueprint<'a>(
        &'a self,
        w: &'a WorkspaceId,
        blueprint: NewBlueprint,
    ) -> BoxFuture<'a, Result<BlueprintView, IndustryError>>;
    fn create_plan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan: NewPlan,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>>;
    /// Marks the job installed in game, consumes the held inputs once and fixes the end time.
    fn install<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        expected_version: u64,
        ends_at: UnixMillis,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>>;
    /// Records the output the pilot delivered. Refused before the job's end time.
    fn deliver<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        quantity: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>>;
    /// Releases a plan that was not installed. An installed plan's inputs are spent.
    fn cancel<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>>;
    fn check_preview<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        lines: Vec<PreviewLine>,
    ) -> BoxFuture<'a, Result<Vec<PreviewDiff>, IndustryError>>;
}
