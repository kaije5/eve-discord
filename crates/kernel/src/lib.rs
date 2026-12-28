//! Shared primitives for every module and platform crate: ids, time, error categories.
//! Depends on no platform crate and knows nothing about Discord, Redis or PostgreSQL.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod attention;
mod carry;
mod clock;
mod colonies;
mod contracts;
mod error;
mod event;
mod finance;
mod grants;
mod ids;
mod incidents;
mod industry;
mod industry_fill;
mod inventory;
mod job;
mod logistics;
mod market;
mod module;
mod money;
mod monitoring;
mod obligation_ports;
mod planning;
mod ports;
mod queue;

pub use attention::{
    AttentionError, AttentionItem, AttentionSource, Band, SourceReport, SourceState, TodayConsole,
    TodayError, TodayView,
};
pub use carry::carry_due_since;
pub use clock::{Clock, ManualClock, SystemClock, UnixMillis};
pub use colonies::{
    Basis, CollectedMovement, CollectedMovements, ColoniesConsole, ColoniesOverview, ColonyError,
    ColonyFlag, ColonyView, ExpectedKind, ExpectedLine, ExpectedProduction, PickupState,
    PickupView, PinView, Quantity,
};
pub use contracts::{
    AppraisalLineView, AppraisalView, ContractSourceView, EvidenceView, ManualItemRequest,
    ManualRequest, ManualStatus, ObligationError, ObligationItemView, ObligationView,
    ObligationsConsole, ObligationsOverview, PlaceView, StockCheckView,
};
pub use error::{ErrorCategory, RetryClass};
pub use event::DomainEvent;
pub use finance::{
    FinanceConsole, FinanceError, FinanceOverview, FinanceRecord, LotRequest, LotView, SaleRequest,
    SaleView, TransferRequest, TransferView, WalletSourceView,
};
pub use grants::{
    AccessToken, AccessTokens, CharacterRemovalListener, FeatureOffer, FeatureSpec, GrantCallback,
    GrantConsole, GrantError, GrantGeneration, GrantId, GrantStatus, GrantView, SourceStatusView,
    StagedSync, SyncError, SyncReport, SyncRun, SyncSource, SyncSourceSpec, SyncState,
    WorkspaceCharacters, WorkspaceDataEraser,
};
pub use ids::{DiscordUserId, EveCharacterId, IdError, RegionId, TypeId, WorkspaceId};
pub use incidents::{
    incident_report, stage_component, IncidentReport, IncidentSignal,
    PLATFORM as PLATFORM_COMPONENT,
};
pub use industry::{
    BlueprintKind, BlueprintView, IndustryConsole, IndustryError, IndustryOverview, JobStatus,
    NewBlueprint, NewPlan, PlanInputView, PlanView, PreviewDiff, PreviewLine, ShortfallLine,
};
pub use industry_fill::{
    DataFreshness, DataSource, FacilityProfile, FormulaStatus, IndustryFill, JobMatch, Known,
    ObservedBlueprint, ObservedBlueprints, PlanDraft, PlanJobMatch, PrefillRequest, Unknown,
    FORMULA_UNCHECKED_LABEL, FORMULA_VERSION,
};
pub use inventory::{
    Availability, FloorLine, GroupKey, InventoryReservations, LocationClass, ManualLine,
    Reservation, ReservationError, ReservationId, ReservationState, ReserveRequest, SnapshotInfo,
    StockConsole, StockError, StockLine, StockOverview, StockSource, TypeCategories, TypeVolumes,
    Volume,
};
pub use job::{DecodeError, Job, JobEnvelope};
pub use logistics::{
    Channel, CustodyEvent, DiscordWorkspaces, EventKind, ExitKind, ExitReport, ExitState, ExitView,
    HoldSpec, HoldView, Leg, LineView, NewLine, NewTrip, RouteNote, Suggestion, TripConsole,
    TripEdit, TripError, TripPhase, TripSummary, TripView,
};
pub use market::{
    BaselineView, CatalogLookup, DemandAudit, DemandedMarket, Freshness, ItemHit,
    MarketBaselineUpdated, MarketDemand, MarketId, MarketInputs, MarketSnapshotUpdated, MarketView,
    PriceObservation, PriceSide, RegionHit, Scope, SnapshotState, StationHit,
};
pub use module::{
    register, BoxedJobRegistration, JobContext, JobError, JobRegistrar, Module, WorkerOptions,
};
pub use money::{Isk, MoneyError};
pub use monitoring::{
    assess, due_unit_id, Assessment, Dependency, DependencyCheck, Evidence, Limits, Outcome,
    PlatformAssessment, PlatformEvidence, PlatformEvidenceProvider, ReasonCode, Stage,
    StageAssessment, StageEvidence, StageEvidenceProvider, Status, Thresholds, MAX_SAMPLE_AGE,
};
pub use obligation_ports::{
    AssetObservations, DepthLevel, DepthQuote, DepthState, MarketDepth, WorkspaceDiscord,
};
pub use planning::{
    DeliveredLine, ExceptionKind, ExceptionView, GoalEdit, GoalState, GoalView, LinePolicy,
    LinePosition, LineSpec, NewGoal, PlanningConsole, PlanningError, PlanningOverview,
    SuggestionKind, SuggestionStatus, SuggestionView, TripDeliveries,
};
pub use ports::{
    ActiveAlertCount, CommandAdmission, DeliveryBlock, DeliveryFailure, DirectMessage,
    MessageAction, NotificationPermission, NotificationPolicy, NotificationSink, OneTimeStore,
    PortError, SessionRecord, SessionStore, UserDataEraser, WindowCounter,
};
pub use queue::Queue;
