//! A migrated temporary SQLite database and fakes of the kernel ports for the logistics tests.
#![allow(dead_code)]

use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Availability, CatalogLookup, ErrorCategory, GroupKey, InventoryReservations, ItemHit,
    ManualClock, PortError, RegionHit, RegionId, Reservation, ReservationError, ReservationId,
    ReservationState, ReserveRequest, StationHit, StockConsole, StockError, StockOverview,
    StockSource, TypeId, TypeVolumes, UnixMillis, Volume, WorkspaceId,
};
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

use crate::{TripService, TripSettings};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const HOME: u64 = 60_000_004;
pub const TRITANIUM: u32 = 34;
pub const PLASTIC_WRAP: u32 = 81_143;
pub const GAS: u32 = 25_268;
/// 0.01 m³ per unit.
pub const SMALL: Volume = Volume(10_000);

pub struct TestDb {
    pub db: Database,
    _dir: TempDir,
}

pub async fn test_db() -> TestDb {
    let dir = tempfile::tempdir().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("test.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    for workspace in [WS, OTHER_WS] {
        sqlx::query(
            "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES (?, 'personal', 0)",
        )
        .bind(workspace)
        .execute(db.pool())
        .await
        .unwrap();
    }
    TestDb { db, _dir: dir }
}

pub fn ws(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

pub fn group(location: u64, type_id: u32) -> GroupKey {
    GroupKey {
        source: StockSource::Character(kernel::EveCharacterId::new(CHARACTER)),
        location_id: location,
        type_id: TypeId::new(type_id),
    }
}

/// In-memory stand-in for the inventory port: stock per group, atomic enough for one task.
#[derive(Default)]
pub struct FakeInventory {
    stock: Mutex<BTreeMap<GroupKey, u64>>,
    reservations: Mutex<HashMap<String, (String, Reservation)>>,
    pub reserve_calls: Mutex<u32>,
    pub disabled: Mutex<bool>,
    pub release_unavailable: Mutex<bool>,
}

impl FakeInventory {
    pub fn with_stock(group: GroupKey, quantity: u64) -> Arc<Self> {
        let fake = Arc::new(Self::default());
        fake.stock.lock().unwrap().insert(group, quantity);
        fake
    }

    pub fn set_stock(&self, group: GroupKey, quantity: u64) {
        self.stock.lock().unwrap().insert(group, quantity);
    }

    pub fn states(&self) -> Vec<(GroupKey, u64, ReservationState)> {
        self.reservations
            .lock()
            .unwrap()
            .values()
            .map(|(_, r)| (r.group, r.quantity, r.state))
            .collect()
    }

    fn held(&self, group: GroupKey) -> u64 {
        self.reservations
            .lock()
            .unwrap()
            .values()
            .filter(|(_, r)| r.group == group && r.state != ReservationState::Released)
            .map(|(_, r)| r.quantity)
            .sum()
    }
}

impl InventoryReservations for FakeInventory {
    fn available<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>> {
        Box::pin(async move {
            let eligible = self.stock.lock().unwrap().get(&group).copied().unwrap_or(0);
            let reserved = self.held(group);
            Ok(Availability {
                eligible,
                reserved,
                floor: 0,
                available: eligible.saturating_sub(reserved),
                deficit: 0,
            })
        })
    }

    fn reserve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ReserveRequest,
    ) -> BoxFuture<'a, Result<Reservation, ReservationError>> {
        Box::pin(async move {
            *self.reserve_calls.lock().unwrap() += 1;
            let key = format!("{}:{}", w.as_str(), request.idempotency_key);
            if let Some((digest, existing)) = self.reservations.lock().unwrap().get(&key) {
                let same = *digest == format!("{:?}{}", request.group, request.quantity);
                return if same {
                    Ok(existing.clone())
                } else {
                    Err(ReservationError::Conflict)
                };
            }
            if *self.disabled.lock().unwrap() {
                return Err(ReservationError::Disabled);
            }
            let available = self.available(w, request.group).await?.available;
            if available < request.quantity {
                return Err(ReservationError::Insufficient { available });
            }
            let id: ReservationId = uuid::Uuid::new_v4().simple().to_string().parse().unwrap();
            let reservation = Reservation {
                id,
                group: request.group,
                quantity: request.quantity,
                state: ReservationState::Active,
            };
            self.reservations.lock().unwrap().insert(
                key,
                (
                    format!("{:?}{}", request.group, request.quantity),
                    reservation.clone(),
                ),
            );
            Ok(reservation)
        })
    }

    fn release<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async move {
            if *self.release_unavailable.lock().unwrap() {
                return Err(ReservationError::Unavailable);
            }
            self.finish(id, ReservationState::Released)
        })
    }

    fn consume<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>> {
        Box::pin(async move { self.finish(id, ReservationState::Consumed) })
    }
}

impl FakeInventory {
    fn finish(&self, id: &ReservationId, target: ReservationState) -> Result<(), ReservationError> {
        let mut all = self.reservations.lock().unwrap();
        let Some((_, r)) = all.values_mut().find(|(_, r)| &r.id == id) else {
            return Err(ReservationError::NotFound);
        };
        match r.state {
            ReservationState::Active => {
                r.state = target;
                Ok(())
            }
            s if s == target => Ok(()),
            _ => Err(ReservationError::WrongState),
        }
    }
}

pub struct FakeVolumes(pub HashMap<u32, Volume>);

impl TypeVolumes for FakeVolumes {
    fn volume(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>> {
        Box::pin(async move { Ok(self.0.get(&type_id.get()).copied()) })
    }
}

pub struct FakeCatalog;

impl CatalogLookup for FakeCatalog {
    fn items(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn regions(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<RegionHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn stations(
        &self,
        _p: &str,
        _r: Option<RegionId>,
        _l: u8,
    ) -> BoxFuture<'_, Result<Vec<StationHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn item_name(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async move { Ok(Some(format!("Item {}", type_id.get()))) })
    }
    fn region_name(&self, _r: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async { Ok(None) })
    }
    fn station(&self, _s: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        Box::pin(async { Ok(None) })
    }
}

/// A stock console that only answers `overview`, from fixed lines.
pub struct FakeStock(pub Mutex<StockOverview>);

fn unavailable<T>() -> BoxFuture<'static, Result<T, StockError>> {
    Box::pin(async { Err(StockError::Unavailable) })
}

impl StockConsole for FakeStock {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<StockOverview, StockError>> {
        Box::pin(async move { Ok(self.0.lock().unwrap().clone()) })
    }
    fn add_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
        _t: TypeId,
        _q: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, StockError>> {
        unavailable()
    }
    fn update_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _s: &'a str,
        _q: u64,
        _v: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, StockError>> {
        unavailable()
    }
    fn delete_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _s: &'a str,
        _v: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        unavailable()
    }
    fn set_alias<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
        _a: &'a str,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        unavailable()
    }
    fn clear_alias<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        unavailable()
    }
    fn set_floor<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _t: TypeId,
        _q: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        unavailable()
    }
}

pub fn empty_overview() -> StockOverview {
    StockOverview {
        lines: Vec::new(),
        snapshots: Vec::new(),
        manual: Vec::new(),
        floors: Vec::new(),
        reservations_enabled: true,
    }
}

pub struct Harness {
    pub db: TestDb,
    pub clock: Arc<ManualClock>,
    pub inventory: Arc<FakeInventory>,
    pub stock: Arc<FakeStock>,
    pub service: Arc<TripService>,
}

impl Harness {
    /// A second service over the same database and stock with dispatch paused: what the same
    /// data looks like after `LOGISTICS__DISPATCH_ENABLED=false`.
    pub fn paused(&self) -> Arc<TripService> {
        Arc::new(TripService::new(
            crate::TripStore::new(self.db.db.clone()),
            self.inventory.clone(),
            Arc::new(FakeVolumes(HashMap::from([
                (TRITANIUM, SMALL),
                (PLASTIC_WRAP, SMALL),
            ]))),
            Arc::new(FakeCatalog),
            Arc::new(FakeStock(Mutex::new(empty_overview()))),
            self.clock.clone(),
            TripSettings {
                exit_stale_after: Duration::from_secs(4 * 3600),
                dispatch_enabled: false,
            },
        ))
    }
}

/// A service over fakes. Tritanium (34) and Plastic Wrap (81143) have a volume of 0.01 m³; gas
/// (25268) has 0.1 m³; type 99 has no volume at all.
pub async fn harness() -> Harness {
    harness_with(true).await
}

pub async fn harness_with(dispatch_enabled: bool) -> Harness {
    let db = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(1_000_000)));
    let inventory = FakeInventory::with_stock(group(HOME, TRITANIUM), 1_000);
    inventory.set_stock(group(HOME, PLASTIC_WRAP), 1_000);
    inventory.set_stock(group(HOME, GAS), 1_000);
    inventory.set_stock(group(HOME, 99), 1_000);
    let volumes = FakeVolumes(HashMap::from([
        (TRITANIUM, SMALL),
        (PLASTIC_WRAP, SMALL),
        (GAS, Volume(100_000)),
    ]));
    let stock = Arc::new(FakeStock(Mutex::new(empty_overview())));
    let service = Arc::new(TripService::new(
        crate::TripStore::new(db.db.clone()),
        inventory.clone(),
        Arc::new(volumes),
        Arc::new(FakeCatalog),
        stock.clone(),
        clock.clone(),
        TripSettings {
            exit_stale_after: Duration::from_secs(4 * 3600),
            dispatch_enabled,
        },
    ));
    Harness {
        db,
        clock,
        inventory,
        stock,
        service,
    }
}

// Keeps `ErrorCategory` used for fakes that need an error value.
pub fn port_error() -> PortError {
    PortError::new(ErrorCategory::TransientInfra, "down")
}

/// One stock line with `available` units free and everything else zero.
pub fn stock_line(group: GroupKey, available: u64) -> kernel::StockLine {
    kernel::StockLine {
        source: group.source,
        location_id: group.location_id,
        location_class: kernel::LocationClass::Station,
        location_label: Some("Home hangar".into()),
        has_alias: true,
        type_id: group.type_id,
        type_name: Some(format!("Item {}", group.type_id.get())),
        eligible: available,
        assembled: 0,
        fitted: 0,
        hold: 0,
        non_transferable: 0,
        unresolved: 0,
        reserved: 0,
        available,
        deficit: 0,
        floor: 0,
        eligible_change: None,
        eligible_volume_micro_m3: None,
    }
}

pub struct FakeDiscord(pub Option<WorkspaceId>);

impl kernel::DiscordWorkspaces for FakeDiscord {
    fn workspace_of(&self, _user: kernel::DiscordUserId) -> BoxFuture<'_, Option<WorkspaceId>> {
        Box::pin(async move { self.0.clone() })
    }
}
