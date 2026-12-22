//! A migrated disposable PostgreSQL database and fakes of the ports planning reads, for the tests.
#![allow(dead_code)]

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    Availability, CollectedMovement, CollectedMovements, ColonyError, DeliveredLine,
    EveCharacterId, ExpectedKind, ExpectedLine, ExpectedProduction, GroupKey, IndustryConsole,
    IndustryError, IndustryOverview, InventoryReservations, JobStatus, LinePolicy, LineSpec,
    ManualClock, NewBlueprint, NewGoal, NewPlan, PlanInputView, PlanView, PortError, PreviewDiff,
    PreviewLine, Quantity, Reservation, ReservationError, ReservationId, ReserveRequest,
    StockSource, TripDeliveries, TypeId, UnixMillis, WorkspaceId,
};

use crate::{PlanningService, PlanningSettings, PlanningStore};

pub use platform_storage::testing::TestDb;

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const HOME: u64 = 60_000_004;
pub const PRODUCT: u32 = 1_230;
/// The planetary input a colony makes.
pub const PI: u32 = 2_000;
/// The input the pilot buys.
pub const BOUGHT: u32 = 34;
pub const DAY: i64 = 86_400_000;
pub const START: i64 = 1_000 * DAY;

pub async fn test_db() -> TestDb {
    let t = TestDb::migrated().await;
    for workspace in [WS, OTHER_WS] {
        sqlx::query(
            "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
        )
        .bind(workspace)
        .execute(t.db.pool())
        .await
        .unwrap();
    }
    t
}

pub fn ws(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

pub fn source() -> StockSource {
    StockSource::Character(EveCharacterId::new(CHARACTER))
}

pub fn group(type_id: u32) -> GroupKey {
    GroupKey {
        source: source(),
        location_id: HOME,
        type_id: TypeId::new(type_id),
    }
}

/// One product that needs a PI input (waits for the colony) and a purchased input.
pub fn goal() -> NewGoal {
    NewGoal {
        name: "Test build".into(),
        product_type_id: TypeId::new(PRODUCT),
        units: 2,
        source: source(),
        location_id: HOME,
        lines: vec![
            LineSpec {
                type_id: TypeId::new(PI),
                quantity: 100,
                policy: LinePolicy::Wait,
            },
            LineSpec {
                type_id: TypeId::new(BOUGHT),
                quantity: 50,
                policy: LinePolicy::Buy,
            },
        ],
    }
}

#[derive(Default)]
pub struct FakeInventory {
    pub free: Mutex<HashMap<GroupKey, u64>>,
}

impl FakeInventory {
    pub fn set(&self, type_id: u32, available: u64) {
        self.free.lock().unwrap().insert(group(type_id), available);
    }
}

impl InventoryReservations for FakeInventory {
    fn available<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>> {
        Box::pin(async move {
            let v = self.free.lock().unwrap().get(&group).copied().unwrap_or(0);
            Ok(Availability {
                eligible: v,
                reserved: 0,
                floor: 0,
                available: v,
                deficit: 0,
            })
        })
    }

    fn reserve<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _r: ReserveRequest,
    ) -> BoxFuture<'a, Result<Reservation, ReservationError>> {
        Box::pin(async { Err(ReservationError::Unavailable) })
    }

    fn release<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async { Err(ReservationError::Unavailable) })
    }

    fn consume<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async { Err(ReservationError::Unavailable) })
    }
}

#[derive(Default)]
pub struct FakeColonies {
    pub expected: Mutex<Vec<ExpectedLine>>,
    pub collected: Mutex<Vec<CollectedMovement>>,
}

impl FakeColonies {
    /// A forecast of `amount` units of `type_id` that ends at `until`.
    pub fn forecast(&self, type_id: u32, amount: u64, until: Option<i64>) {
        self.expected.lock().unwrap().push(ExpectedLine {
            character: EveCharacterId::new(CHARACTER),
            planet_id: 40_000_001,
            pin_id: 1,
            type_id: TypeId::new(type_id),
            kind: ExpectedKind::Extraction,
            quantity: Quantity::assumed(amount),
            until: until.map(UnixMillis),
            observed_at: UnixMillis(START),
        });
    }

    pub fn clear_forecast(&self) {
        self.expected.lock().unwrap().clear();
    }

    pub fn pickup(&self, id: &str, type_id: u32, quantity: u64, at: i64) {
        self.collected.lock().unwrap().push(CollectedMovement {
            pickup_id: id.into(),
            character: EveCharacterId::new(CHARACTER),
            planet_id: 40_000_001,
            type_id: TypeId::new(type_id),
            quantity,
            confirmed_at: UnixMillis(at),
        });
    }
}

impl ExpectedProduction for FakeColonies {
    fn expected<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<ExpectedLine>, ColonyError>> {
        Box::pin(async move { Ok(self.expected.lock().unwrap().clone()) })
    }
}

impl CollectedMovements for FakeColonies {
    fn collected<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<CollectedMovement>, ColonyError>> {
        Box::pin(async move { Ok(self.collected.lock().unwrap().clone()) })
    }
}

#[derive(Default)]
pub struct FakeIndustry {
    pub plans: Mutex<Vec<PlanView>>,
}

impl FakeIndustry {
    pub fn set(&self, id: &str, status: JobStatus, held: &[(u32, u64)], delivered: Option<u64>) {
        let mut plans = self.plans.lock().unwrap();
        plans.retain(|p| p.id != id);
        plans.push(PlanView {
            id: id.into(),
            name: "job".into(),
            blueprint_id: "bp".into(),
            product_type_id: TypeId::new(PRODUCT),
            runs: 2,
            facility_modifiers_bp: vec![],
            inputs: held
                .iter()
                .map(|(t, q)| PlanInputView {
                    type_id: TypeId::new(*t),
                    quantity: *q,
                    reservation_held: matches!(status, JobStatus::Reserved),
                })
                .collect(),
            status,
            ends_at: None,
            install_fee: None,
            expected_output: 2,
            delivered_output: delivered,
            version: 1,
        });
    }
}

impl IndustryConsole for FakeIndustry {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<IndustryOverview, IndustryError>> {
        Box::pin(async move {
            Ok(IndustryOverview {
                blueprints: vec![],
                plans: self.plans.lock().unwrap().clone(),
                plans_enabled: true,
            })
        })
    }

    fn add_blueprint<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _b: NewBlueprint,
    ) -> BoxFuture<'a, Result<kernel::BlueprintView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }

    fn create_plan<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _p: NewPlan,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }

    fn install<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _v: u64,
        _e: UnixMillis,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }

    fn deliver<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _q: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }

    fn cancel<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }

    fn check_preview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _l: Vec<PreviewLine>,
    ) -> BoxFuture<'a, Result<Vec<PreviewDiff>, IndustryError>> {
        Box::pin(async { Err(IndustryError::Unavailable) })
    }
}

#[derive(Default)]
pub struct FakeTrips {
    pub lines: Mutex<Vec<DeliveredLine>>,
}

impl FakeTrips {
    /// A return line of a trip that carries `requirement_ref`, delivered `delivered` so far.
    pub fn set(
        &self,
        line_id: &str,
        requirement_ref: &str,
        type_id: u32,
        planned: u64,
        delivered: u64,
    ) {
        let mut lines = self.lines.lock().unwrap();
        lines.retain(|l| l.line_id != line_id);
        lines.push(DeliveredLine {
            line_id: line_id.into(),
            requirement_ref: requirement_ref.into(),
            type_id: TypeId::new(type_id),
            planned,
            delivered,
        });
    }
}

impl TripDeliveries for FakeTrips {
    fn delivered<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        prefix: &'a str,
    ) -> BoxFuture<'a, Result<Vec<DeliveredLine>, PortError>> {
        Box::pin(async move {
            Ok(self
                .lines
                .lock()
                .unwrap()
                .iter()
                .filter(|l| l.requirement_ref.starts_with(prefix))
                .cloned()
                .collect())
        })
    }
}

pub struct Rig {
    pub t: TestDb,
    pub service: PlanningService,
    pub inventory: Arc<FakeInventory>,
    pub colonies: Arc<FakeColonies>,
    pub industry: Arc<FakeIndustry>,
    pub trips: Arc<FakeTrips>,
    pub clock: Arc<ManualClock>,
}

impl Rig {
    pub fn service_with(&self, suggestions_enabled: bool) -> PlanningService {
        PlanningService::new(
            PlanningStore::new(self.t.db.clone()),
            self.inventory.clone(),
            self.colonies.clone(),
            self.colonies.clone(),
            self.industry.clone(),
            self.trips.clone(),
            self.clock.clone(),
            PlanningSettings {
                suggestions_enabled,
            },
        )
    }
}

pub async fn rig() -> Rig {
    let t = test_db().await;
    let inventory = Arc::new(FakeInventory::default());
    let colonies = Arc::new(FakeColonies::default());
    let industry = Arc::new(FakeIndustry::default());
    let trips = Arc::new(FakeTrips::default());
    let clock = Arc::new(ManualClock::new(UnixMillis(START)));
    let service = PlanningService::new(
        PlanningStore::new(t.db.clone()),
        inventory.clone(),
        colonies.clone(),
        colonies.clone(),
        industry.clone(),
        trips.clone(),
        clock.clone(),
        PlanningSettings {
            suggestions_enabled: true,
        },
    );
    Rig {
        t,
        service,
        inventory,
        colonies,
        industry,
        trips,
        clock,
    }
}
