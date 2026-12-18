//! A migrated temporary SQLite database and sample data for the contracts tests.
#![allow(dead_code)]

use std::time::Duration;

use kernel::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

use crate::{
    ContractKind, Imported, ItemKind, ItemsState, NewItem, NewManual, Role, Side, Status,
    SyncCommit,
};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const OTHER_CHARACTER: u64 = 2_112_625_999;
pub const JITA: u64 = 60_003_760;
pub const AMARR: u64 = 60_008_494;
pub const DAY: i64 = 86_400_000;
/// "Now" of most tests: far from zero so deadlines and ages are visible.
pub const NOW: i64 = 1_000 * DAY;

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
        seed_workspace(&db, workspace).await;
    }
    TestDb { db, _dir: dir }
}

pub async fn seed_workspace(db: &Database, workspace: &str) {
    sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES (?, 'personal', 0)")
        .bind(workspace)
        .execute(db.pool())
        .await
        .unwrap();
}

pub async fn delete_workspace_row(db: &Database, workspace: &str) {
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = ?")
        .bind(workspace)
        .execute(db.pool())
        .await
        .unwrap();
}

pub fn ws(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

pub fn character() -> EveCharacterId {
    EveCharacterId::new(CHARACTER)
}

pub fn item(type_id: u32, quantity: u64, side: Side) -> NewItem {
    NewItem {
        type_id: TypeId::new(type_id),
        quantity,
        side,
        kind: ItemKind::Stack,
    }
}

/// An open item exchange issued by the character, offering 100 Tritanium for 5 000 ISK.
pub fn exchange(contract_id: u64) -> Imported {
    Imported {
        contract_id,
        kind: ContractKind::ItemExchange,
        role: Role::Issuer,
        status: Status::Outstanding,
        title: "tritanium".into(),
        start_location_id: Some(JITA),
        end_location_id: Some(JITA),
        isk_in: 500_000,
        isk_out: 0,
        collateral: 0,
        volume_micro_m3: None,
        issued_at: UnixMillis(NOW - DAY),
        expires_at: UnixMillis(NOW + 13 * DAY),
        accepted_at: None,
        completed_at: None,
        days_to_complete: None,
        acceptor_id: 0,
        items_state: ItemsState::Known,
        items: vec![item(34, 100, Side::Give)],
    }
}

/// An open courier offered to the character: 12 500 m³ from Jita to Amarr.
pub fn courier(contract_id: u64) -> Imported {
    Imported {
        contract_id,
        kind: ContractKind::Courier,
        role: Role::Assignee,
        status: Status::Outstanding,
        title: "freight".into(),
        start_location_id: Some(JITA),
        end_location_id: Some(AMARR),
        isk_in: 25_000_000,
        isk_out: 0,
        collateral: 100_000_000,
        volume_micro_m3: Some(12_500_000_000),
        issued_at: UnixMillis(NOW - DAY),
        expires_at: UnixMillis(NOW + 2 * DAY),
        accepted_at: None,
        completed_at: None,
        days_to_complete: Some(3),
        acceptor_id: 0,
        items_state: ItemsState::Sealed,
        items: Vec::new(),
    }
}

pub fn commit(now: i64, contracts: Vec<Imported>) -> SyncCommit {
    SyncCommit {
        workspace: ws(WS),
        character: character(),
        now: UnixMillis(now),
        observed_at: Some(UnixMillis(now - 1_000)),
        skipped_invalid: 0,
        skipped_other: 0,
        contracts,
    }
}

/// A manual sealed courier of 5 000 m³ with a reward and collateral.
pub fn manual_courier() -> NewManual {
    NewManual {
        kind: ContractKind::Courier,
        title: "hand-off".into(),
        start_location_id: Some(JITA),
        end_location_id: Some(AMARR),
        isk_in: 1_000_000,
        isk_out: 0,
        collateral: 50_000_000,
        volume_micro_m3: Some(5_000_000_000),
        expires_at: Some(UnixMillis(NOW + 5 * DAY)),
        items: Vec::new(),
    }
}

// ---- fakes for the ports the service consumes -----------------------------------------------

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    AssetObservations, Availability, CatalogLookup, DepthQuote, DepthState, GroupKey,
    InventoryReservations, ItemHit, MarketDemand, MarketDepth, MarketId, PortError, RegionHit,
    RegionId, Reservation, ReservationError, ReservationId, ReserveRequest, StationHit,
};

#[derive(Default)]
pub struct FakeDepth {
    pub quotes: Mutex<HashMap<(u64, u32), DepthQuote>>,
    pub calls: Mutex<u32>,
}

impl MarketDepth for FakeDepth {
    fn depth(
        &self,
        location: u64,
        type_id: TypeId,
    ) -> BoxFuture<'_, Result<DepthQuote, PortError>> {
        Box::pin(async move {
            *self.calls.lock().unwrap() += 1;
            Ok(self
                .quotes
                .lock()
                .unwrap()
                .get(&(location, type_id.get()))
                .cloned()
                .unwrap_or_else(|| DepthQuote::without_prices(DepthState::NotCollected)))
        })
    }
}

#[derive(Default)]
pub struct FakeAssets {
    pub latest: Mutex<HashMap<u64, UnixMillis>>,
}

impl AssetObservations for FakeAssets {
    fn latest<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<UnixMillis>, PortError>> {
        Box::pin(async move { Ok(self.latest.lock().unwrap().get(&c.get()).copied()) })
    }
}

#[derive(Default)]
pub struct FakeDemand {
    pub unavailable: std::sync::atomic::AtomicBool,
    pub holds: Mutex<HashMap<String, Vec<(String, MarketId)>>>,
}

impl MarketDemand for FakeDemand {
    fn hold(&self, _h: String, _m: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async { Ok(()) })
    }
    fn release(&self, _h: String) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async { Ok(()) })
    }
    fn replace_holds(
        &self,
        prefix: String,
        holds: Vec<(String, MarketId)>,
    ) -> BoxFuture<'_, Result<Vec<String>, PortError>> {
        Box::pin(async move {
            if self.unavailable.load(std::sync::atomic::Ordering::SeqCst) {
                return Err(PortError::new(
                    kernel::ErrorCategory::TransientInfra,
                    "fixture unavailable",
                ));
            }
            self.holds.lock().unwrap().insert(prefix, holds);
            Ok(Vec::new())
        })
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
        Box::pin(async move {
            Ok(match type_id.get() {
                34 => Some("Tritanium".to_owned()),
                35 => Some("Pyerite".to_owned()),
                _ => None,
            })
        })
    }
    fn region_name(&self, _r: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async { Ok(None) })
    }
    fn station(&self, station_id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        Box::pin(async move {
            Ok((station_id == JITA).then(|| StationHit {
                station_id,
                name: "Jita IV - Moon 4".into(),
                region_id: RegionId::new(10_000_002),
            }))
        })
    }
}

/// Answers `available` from a table; the other calls are not used by this module.
#[derive(Default)]
pub struct FakeStock {
    pub available: Mutex<HashMap<(u64, u64, u32), u64>>,
}

impl InventoryReservations for FakeStock {
    fn available<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>> {
        Box::pin(async move {
            let kernel::StockSource::Character(c) = group.source else {
                return Err(ReservationError::Invalid);
            };
            let n = self
                .available
                .lock()
                .unwrap()
                .get(&(c.get(), group.location_id, group.type_id.get()))
                .copied()
                .unwrap_or(0);
            Ok(Availability {
                eligible: n,
                reserved: 0,
                floor: 0,
                available: n,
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

/// A fresh quote with one ask and one bid level for Tritanium.
pub fn trit_quote(ask: i64, bid: i64, volume: u64) -> DepthQuote {
    use kernel::{DepthLevel, Freshness, Isk};
    DepthQuote {
        state: DepthState::Quoted,
        observed_at: Some(UnixMillis(NOW - 60_000)),
        freshness: Freshness::Fresh,
        asks: vec![DepthLevel {
            price: Isk::from_hundredths(ask),
            volume,
        }],
        bids: vec![DepthLevel {
            price: Isk::from_hundredths(bid),
            volume,
        }],
        asks_truncated: false,
        bids_truncated: false,
    }
}

pub struct World {
    pub t: TestDb,
    pub store: crate::SqliteContractsStore,
    pub clock: Arc<kernel::ManualClock>,
    pub depth: Arc<FakeDepth>,
    pub assets: Arc<FakeAssets>,
    pub demand: Arc<FakeDemand>,
    pub stock: Arc<FakeStock>,
    pub service: crate::ObligationsService,
}

pub async fn world() -> World {
    let t = test_db().await;
    let store = crate::SqliteContractsStore::new(t.db.clone());
    let clock = Arc::new(kernel::ManualClock::new(UnixMillis(NOW)));
    let depth = Arc::new(FakeDepth::default());
    let assets = Arc::new(FakeAssets::default());
    let demand = Arc::new(FakeDemand::default());
    let stock = Arc::new(FakeStock::default());
    let service = crate::ObligationsService::new(crate::ObligationsDeps {
        store: store.clone(),
        clock: clock.clone(),
        depth: depth.clone(),
        assets: Some(assets.clone()),
        demand: demand.clone(),
        catalog: Arc::new(FakeCatalog),
        stock: Some(stock.clone()),
        imports_enabled: true,
        reminders_enabled: true,
    });
    World {
        t,
        store,
        clock,
        depth,
        assets,
        demand,
        stock,
        service,
    }
}
