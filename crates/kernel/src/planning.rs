//! Ports and shared types for the production planner (P08, ADR 0037). The `planning` module owns
//! goals, requirement lines, suggestions and receipts; the web layer reaches it through
//! [`PlanningConsole`]. Planning reads trips only through [`TripDeliveries`].
//!
//! Three amounts partition every requirement: `needed_now` (stock or goods in hand),
//! `expected_locally` (a colony forecast, never owned) and `still_to_buy`.

use futures_util::future::BoxFuture;

use crate::{PortError, StockSource, TypeId, UnixMillis, WorkspaceId};

/// What the pilot wants done about the part of a requirement that stock does not cover.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LinePolicy {
    /// Wait for what colonies are forecast to produce, buy only the rest.
    Wait,
    /// Buy everything stock does not cover; ignore forecasts.
    Buy,
}

/// One input of a goal. Lines are identified by type inside a goal.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LineSpec {
    pub type_id: TypeId,
    pub quantity: u64,
    pub policy: LinePolicy,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewGoal {
    pub name: String,
    pub product_type_id: TypeId,
    /// Units of the product the pilot wants.
    pub units: u64,
    /// Where the inputs are expected to be: one source and location, as for an industry plan.
    pub source: StockSource,
    pub location_id: u64,
    pub lines: Vec<LineSpec>,
}

/// Replaces the goal's name, units and inputs. A line whose type is missing is retired; a new
/// type is a new line; a changed quantity or policy raises the line's revision.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GoalEdit {
    pub name: String,
    pub units: u64,
    pub lines: Vec<LineSpec>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GoalState {
    Active,
    /// The linked industry plan was delivered.
    Completed,
    Cancelled,
}

/// How one input stands. The three amounts add up to `quantity` for an active goal. A consumed
/// goal shows all three as zero: the job has taken its inputs.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LinePosition {
    pub line_no: u32,
    pub revision: u32,
    pub type_id: TypeId,
    pub quantity: u64,
    pub policy: LinePolicy,
    /// Units already received through confirmed pickups and delivered trip lines.
    pub received: u64,
    pub needed_now: u64,
    /// Forecast only. Never owned, never reservable.
    pub expected_locally: u64,
    pub still_to_buy: u64,
    /// A committed pickup was missed and the line waits for an explicit replan.
    pub blocked: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SuggestionKind {
    Pickup,
    Shopping,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SuggestionStatus {
    /// Owned by the planner: rewritten or superseded by refresh.
    Open,
    /// Accepted by the pilot. The planner never changes or cancels it.
    Committed,
    Superseded,
    Fulfilled,
    /// A committed pickup whose forecast ran out before the goods arrived.
    Missed,
    /// A missed pickup the pilot replanned.
    Replanned,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SuggestionView {
    pub id: String,
    pub line_no: u32,
    pub line_revision: u32,
    pub type_id: TypeId,
    pub kind: SuggestionKind,
    pub quantity: u64,
    pub status: SuggestionStatus,
    /// `planning:{goal}:{line}:{revision}`: put it on the trip line that fulfils the shopping
    /// suggestion so the delivery is found again.
    pub requirement_ref: String,
    /// A pickup's forecast ends here, if bounded.
    pub due_at: Option<UnixMillis>,
    /// Units received for this suggestion so far.
    pub received: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExceptionKind {
    MissedPickup,
    /// A committed suggestion no longer matches the goal. The planner leaves it for the pilot.
    CommittedOutdated,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ExceptionView {
    pub goal_id: String,
    pub line_no: u32,
    pub kind: ExceptionKind,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GoalView {
    pub id: String,
    pub name: String,
    pub product_type_id: TypeId,
    pub units: u64,
    pub source: StockSource,
    pub location_id: u64,
    pub state: GoalState,
    pub version: u64,
    pub plan_id: Option<String>,
    /// The linked job has taken its inputs. Set once.
    pub inputs_consumed: bool,
    /// Output the linked plan delivered. Finished but undelivered output is `None`.
    pub delivered_output: Option<u64>,
    pub surplus_exportable: u64,
    pub exported: u64,
    pub lines: Vec<LinePosition>,
    pub suggestions: Vec<SuggestionView>,
    pub exceptions: Vec<ExceptionView>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlanningOverview {
    pub goals: Vec<GoalView>,
    /// False while suggestions are switched off. Goals, receipts and exports keep working.
    pub suggestions_enabled: bool,
}

/// A planning failure. `Invalid` text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum PlanningError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    /// The goal or suggestion changed or is in the wrong state.
    #[error("the goal changed; reload it and try again")]
    Conflict,
    /// An export above the delivered surplus.
    #[error("only {available} of delivered surplus can be exported")]
    Exceeds { available: u64 },
    #[error("suggestions are switched off")]
    SuggestionsOff,
    #[error("planning is unavailable")]
    Unavailable,
}

/// One trip return line carrying a requirement reference, with what was delivered so far.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DeliveredLine {
    /// The trip line's id; one receipt per line.
    pub line_id: String,
    pub requirement_ref: String,
    pub type_id: TypeId,
    pub planned: u64,
    /// Cumulative delivered total of the line.
    pub delivered: u64,
}

/// Read-only view of delivered trip lines whose reference starts with a prefix.
pub trait TripDeliveries: Send + Sync {
    fn delivered<'a>(
        &'a self,
        w: &'a WorkspaceId,
        ref_prefix: &'a str,
    ) -> BoxFuture<'a, Result<Vec<DeliveredLine>, PortError>>;
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait PlanningConsole: Send + Sync {
    /// Refreshes every active goal (idempotent) and returns all goals.
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<PlanningOverview, PlanningError>>;
    fn create_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal: NewGoal,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    fn edit_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        edit: GoalEdit,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// Reconciles receipts, plan state and suggestions. Repeating it changes nothing.
    fn refresh<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// The pilot accepts an open suggestion. Repeating it is safe.
    fn commit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        suggestion_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// Closes a missed pickup, raises the line's revision and sets its policy.
    fn replan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        line_no: u32,
        policy: LinePolicy,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// Links an industry plan that makes the goal's product.
    fn link_plan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        plan_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// Records exporting `quantity` of delivered surplus. Repeating the same key is safe.
    fn export_surplus<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        quantity: u64,
        key: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
    /// Cancels the goal. Committed suggestions and trips are left as they are.
    fn cancel_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn error_text_is_safe_to_show() {
        for e in [
            PlanningError::Invalid("bad"),
            PlanningError::NotFound,
            PlanningError::Conflict,
            PlanningError::Exceeds { available: 3 },
            PlanningError::SuggestionsOff,
            PlanningError::Unavailable,
        ] {
            let text = e.to_string();
            assert!(!text.is_empty() && !text.contains("sql"), "{text}");
        }
    }

    #[test]
    fn exceeds_names_the_available_surplus() {
        assert_eq!(
            PlanningError::Exceeds { available: 7 }.to_string(),
            "only 7 of delivered surplus can be exported"
        );
    }
}
