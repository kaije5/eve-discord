//! Ports and shared types for trips (P05, ADR 0031). The `logistics` module owns trips; the web
//! layer and Discord reach them only through these types.

use futures_util::future::BoxFuture;

use crate::{DiscordUserId, GroupKey, TypeId, UnixMillis, WorkspaceId};

/// The two directions of a round trip. Capacity is counted per leg: the same hold carries one
/// load out and another back.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum Leg {
    Outbound,
    Return,
}

/// What the pilot reported about the way out.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExitKind {
    Gate,
    Wormhole,
}

/// Age of the pilot's exit report against the configured limit.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExitState {
    Fresh,
    Stale,
}

/// Where a trip stands. Derived from its lines, never stored, so it cannot disagree with them.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TripPhase {
    Draft,
    Allocated,
    PartiallyPickedUp,
    InTransit,
    PartiallyDelivered,
    Reconciled,
    Cancelled,
}

/// Which interface confirmed a step. Kept in the custody history.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Channel {
    Web,
    Discord,
}

/// What a custody event records.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EventKind {
    Allocated,
    Collected,
    Delivered,
    /// Goods taken back to stock; nothing is created automatically.
    Returned,
    Lost,
    /// A reservation was released because the trip was cancelled before collection.
    Released,
}

/// A hold the pilot declared. `accepted` is `None` for a general hold (any item with a known
/// volume) and the explicit list for a specialised one.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HoldView {
    pub id: String,
    pub name: String,
    pub capacity_micro_m3: u64,
    pub accepted: Option<Vec<TypeId>>,
    pub used_outbound_micro_m3: u64,
    pub used_return_micro_m3: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ExitView {
    pub label: String,
    pub kind: ExitKind,
    pub reported_at: UnixMillis,
    pub state: ExitState,
}

/// One manifest or shopping row, with every unit accounted for: `collected` of `quantity`, and
/// of the collected units `delivered`, `returned` and `lost`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LineView {
    pub id: String,
    pub leg: Leg,
    pub type_id: TypeId,
    pub type_name: Option<String>,
    pub quantity: u64,
    pub hold_id: String,
    pub loaded_volume_micro_m3: u64,
    /// The stock group an outbound line draws from; `None` for a return line.
    pub source: Option<GroupKey>,
    pub requirement_ref: String,
    /// Optional ceiling for the whole line, in ISK hundredths.
    pub value_limit_hundredths: Option<i64>,
    pub allocated: bool,
    pub collected: u64,
    pub delivered: u64,
    pub returned: u64,
    pub lost: u64,
}

impl LineView {
    /// Units still to collect.
    #[must_use]
    pub fn to_collect(&self) -> u64 {
        self.quantity.saturating_sub(self.collected)
    }

    /// Collected units not yet delivered, returned or lost: still in the pilot's custody.
    #[must_use]
    pub fn in_custody(&self) -> u64 {
        self.collected
            .saturating_sub(self.delivered + self.returned + self.lost)
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CustodyEvent {
    pub at: UnixMillis,
    pub kind: EventKind,
    pub type_id: TypeId,
    pub quantity: u64,
    pub total_after: u64,
    pub channel: Channel,
}

/// Jumps the pilot entered for one leg. `None` stays unknown; it is never shown as zero.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct RouteNote {
    pub gate_jumps: Option<u32>,
    pub wormhole_crossings: Option<u32>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TripView {
    pub id: String,
    pub name: String,
    pub version: u64,
    pub phase: TripPhase,
    /// Collected units that are neither delivered, returned nor lost.
    pub custody_open: bool,
    pub origin_label: String,
    pub destination_label: String,
    pub outbound: RouteNote,
    pub inbound: RouteNote,
    pub exit: Option<ExitView>,
    pub holds: Vec<HoldView>,
    pub lines: Vec<LineView>,
    pub history: Vec<CustodyEvent>,
    pub dispatch_enabled: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TripSummary {
    pub id: String,
    pub name: String,
    pub version: u64,
    pub phase: TripPhase,
    pub custody_open: bool,
    pub updated_at: UnixMillis,
    /// Units not yet collected, across both legs.
    pub to_collect: u64,
    /// Collected units still with the pilot.
    pub in_custody: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewTrip {
    pub name: String,
    pub origin_label: String,
    pub destination_label: String,
}

/// A trip's editable header. `outbound` and `inbound` replace the stored notes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TripEdit {
    pub name: String,
    pub origin_label: String,
    pub destination_label: String,
    pub outbound: RouteNote,
    pub inbound: RouteNote,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HoldSpec {
    pub name: String,
    pub capacity_micro_m3: u64,
    pub accepted: Option<Vec<TypeId>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ExitReport {
    pub label: String,
    pub kind: ExitKind,
}

/// A line to add. An outbound line names the stock group it draws from; a return line does not.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NewLine {
    pub leg: Leg,
    pub hold_id: String,
    pub type_id: TypeId,
    pub quantity: u64,
    pub source: Option<GroupKey>,
    pub requirement_ref: String,
    pub value_limit_hundredths: Option<i64>,
}

/// Stock available at the trip's origin that could be loaded: a read-only suggestion.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Suggestion {
    pub group: GroupKey,
    pub type_name: Option<String>,
    pub location_label: Option<String>,
    pub available: u64,
    /// Units that fit the general holds' remaining outbound capacity; `None` when the volume is
    /// unknown.
    pub fits: Option<u64>,
}

/// A trip failure. Text is a fixed, safe sentence.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum TripError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    /// The trip or line changed since the caller read it.
    #[error("the trip changed; reload it and try again")]
    Conflict,
    /// The load does not fit; `fits` units would.
    #[error("only {fits} fit")]
    DoesNotFit { fits: u64 },
    /// A rule stops the action; the text says what to do.
    #[error("{0}")]
    Blocked(&'static str),
    #[error("only {available} available")]
    Insufficient { available: u64 },
    #[error("dispatch is paused")]
    Paused,
    #[error("trips are unavailable")]
    Unavailable,
}

/// What the web layer and Discord call. Every method takes the workspace of the signed-in session
/// or the Discord user's own workspace; a trip or line of another workspace is `NotFound`.
pub trait TripConsole: Send + Sync {
    fn list<'a>(&'a self, w: &'a WorkspaceId)
        -> BoxFuture<'a, Result<Vec<TripSummary>, TripError>>;
    fn get<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn create<'a>(
        &'a self,
        w: &'a WorkspaceId,
        new: NewTrip,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn edit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        edit: TripEdit,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn add_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        hold: HoldSpec,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn remove_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        hold: &'a str,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// Sets or confirms the exit report; the report time is now.
    fn report_exit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        exit: ExitReport,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn add_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        line: NewLine,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn remove_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        line: &'a str,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// Reserves the stock of every outbound line. Repeating it is safe.
    fn allocate<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// "Collected is now `target`; I saw `expected`." Idempotent.
    fn collect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// "Delivered is now `target`; I saw `expected`." Idempotent.
    fn deliver<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// "Returned (or lost) is now `target`; I saw `expected`." Idempotent. `lost` picks which.
    fn resolve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        lost: bool,
        channel: Channel,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    /// Releases what is not collected and leaves what is collected in custody.
    fn cancel<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
    ) -> BoxFuture<'a, Result<TripView, TripError>>;
    fn suggestions<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
    ) -> BoxFuture<'a, Result<Vec<Suggestion>, TripError>>;
    /// Open trips of the Discord user's own workspace, if any, for the command and its buttons.
    fn open_trips_for_discord<'a>(
        &'a self,
        user: DiscordUserId,
    ) -> BoxFuture<'a, Result<Vec<TripView>, TripError>>;
}

/// Resolves a Discord user to the workspace they already have. Never creates one: a Discord
/// user with no workspace has no trips.
pub trait DiscordWorkspaces: Send + Sync {
    fn workspace_of(&self, user: DiscordUserId) -> BoxFuture<'_, Option<WorkspaceId>>;
}
