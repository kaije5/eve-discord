//! P05 acceptance over real SQLite and the real inventory module: a manual trip is planned,
//! allocated, collected from Discord, delivered from the "web" console path with the same state,
//! a repeated confirmation changes nothing, dispatch is paused while the manifest and custody
//! history stay, and the workspace eraser removes the lot. No Redis is involved: trips live only
//! in SQLite, so losing Redis cannot change them.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use accounts::SqliteAccountStore;
use futures_util::future::BoxFuture;
use kernel::{
    CatalogLookup, Channel, DiscordUserId, EventKind, GroupKey, HoldSpec, ItemHit, Leg,
    ManualClock, NewLine, NewTrip, PortError, RegionHit, RegionId, StationHit, StockConsole as _,
    StockSource, TripError, TripPhase, TypeId, TypeVolumes, UnixMillis, Volume,
    WorkspaceDataEraser as _, WorkspaceId,
};
use logistics::{TripActions, TripEraser, TripService, TripSettings, TripStore};
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

const JITA: u64 = 60_003_760;
const TRITANIUM: u32 = 34;
const USER: u64 = 4_242_424_242;
const NOW: i64 = 1_797_343_200_000;

struct Catalog;

impl CatalogLookup for Catalog {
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
    fn item_name(&self, t: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async move { Ok((t.get() == TRITANIUM).then(|| "Tritanium".to_owned())) })
    }
    fn region_name(&self, _r: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async { Ok(None) })
    }
    fn station(&self, id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        Box::pin(async move {
            Ok((id == JITA).then(|| StationHit {
                station_id: JITA,
                name: "Jita IV - Moon 4".to_owned(),
                region_id: RegionId::new(10_000_002),
            }))
        })
    }
}

impl TypeVolumes for Catalog {
    fn volume(&self, t: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>> {
        // 0.01 m³ per unit.
        Box::pin(async move { Ok((t.get() == TRITANIUM).then_some(Volume(10_000))) })
    }
}

struct Rig {
    _dir: TempDir,
    db: Database,
    workspace: WorkspaceId,
    stock: Arc<inventory::StockService>,
    service: Arc<TripService>,
    actions: TripActions,
}

async fn rig(dispatch_enabled: bool) -> Rig {
    let dir = tempfile::tempdir().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("e2e.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let accounts = Arc::new(SqliteAccountStore::new(db.clone()));
    let workspace = accounts_workspace(&accounts).await;
    let inv_store = inventory::SqliteInventoryStore::new(db.clone());
    let stock = Arc::new(inventory::StockService::new(
        inv_store.clone(),
        Arc::new(Catalog),
        Arc::new(Catalog),
        clock.clone(),
        true,
    ));
    let reservations = Arc::new(inventory::ReservationService::new(
        inv_store,
        clock.clone(),
        true,
    ));
    let service = Arc::new(
        TripService::new(
            TripStore::new(db.clone()),
            reservations,
            Arc::new(Catalog),
            Arc::new(Catalog),
            stock.clone(),
            clock,
            TripSettings {
                exit_stale_after: Duration::from_secs(240 * 60),
                dispatch_enabled,
            },
        )
        .with_discord(accounts.clone()),
    );
    let actions = TripActions::new(service.clone(), accounts);
    Rig {
        _dir: dir,
        db,
        workspace,
        stock,
        service,
        actions,
    }
}

async fn accounts_workspace(store: &SqliteAccountStore) -> WorkspaceId {
    use accounts::AccountStore as _;
    store
        .ensure_discord_workspace(DiscordUserId::new(USER), UnixMillis(NOW))
        .await
        .unwrap()
}

fn source() -> GroupKey {
    GroupKey {
        source: StockSource::Manual,
        location_id: JITA,
        type_id: TypeId::new(TRITANIUM),
    }
}

/// A one-hold trip with 50 Tritanium outbound and 30 back, allocated against 80 in stock.
async fn allocated(r: &Rig) -> kernel::TripView {
    r.stock
        .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 80)
        .await
        .unwrap();
    let w = &r.workspace;
    let t = r
        .service
        .create(
            w,
            NewTrip {
                name: "Jita run".into(),
                origin_label: "Jita".into(),
                destination_label: "Home".into(),
            },
        )
        .await
        .unwrap();
    let t = r
        .service
        .add_hold(
            w,
            &t.id,
            t.version,
            HoldSpec {
                name: "Cargo".into(),
                capacity_micro_m3: 100_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    let hold = t.holds[0].id.clone();
    let out = NewLine {
        leg: Leg::Outbound,
        hold_id: hold.clone(),
        type_id: TypeId::new(TRITANIUM),
        quantity: 50,
        source: Some(source()),
        requirement_ref: "manual".into(),
        value_limit_hundredths: None,
    };
    let t = r.service.add_line(w, &t.id, t.version, out).await.unwrap();
    let back = NewLine {
        leg: Leg::Return,
        hold_id: hold,
        type_id: TypeId::new(TRITANIUM),
        quantity: 30,
        source: None,
        requirement_ref: "build A".into(),
        value_limit_hundredths: None,
    };
    let t = r.service.add_line(w, &t.id, t.version, back).await.unwrap();
    r.service.allocate(w, &t.id, t.version).await.unwrap()
}

fn line(t: &kernel::TripView, leg: Leg) -> kernel::LineView {
    t.lines.iter().find(|l| l.leg == leg).unwrap().clone()
}

#[tokio::test]
async fn discord_and_web_confirmations_share_one_state_and_repeat_safely() {
    let r = rig(true).await;
    let t = allocated(&r).await;
    let out = line(&t, Leg::Outbound);
    assert_eq!(t.phase, TripPhase::Allocated);

    // Discord: collect all 50 from the card's button.
    let card = r.actions.card_for(DiscordUserId::new(USER)).await.unwrap();
    let collect_id = format!("trip:c:{}:0:50", out.id);
    assert!(
        card.buttons.iter().any(|(id, _)| *id == collect_id),
        "{:?}",
        card.buttons
    );
    let said = r.actions.press(DiscordUserId::new(USER), &collect_id).await;
    assert!(said.contains("50 of 50"), "{said}");

    // Web path: the same total again is a no-op success, not a second collection.
    let again = r
        .service
        .collect(&r.workspace, &out.id, 0, 50, Channel::Web)
        .await
        .unwrap();
    assert_eq!(line(&again, Leg::Outbound).collected, 50);
    assert_eq!(
        again
            .history
            .iter()
            .filter(|e| e.quantity == 50 && e.kind == EventKind::Collected)
            .count(),
        1
    );
    // A second Discord press of the same button is also harmless.
    let twice = r.actions.press(DiscordUserId::new(USER), &collect_id).await;
    assert!(twice.contains("50 of 50"), "{twice}");

    // Web: deliver 50, then Discord shows nothing left to deliver.
    let done = r
        .service
        .deliver(&r.workspace, &out.id, 0, 50, Channel::Web)
        .await
        .unwrap();
    assert_eq!(line(&done, Leg::Outbound).delivered, 50);
    let stale = r
        .actions
        .press(DiscordUserId::new(USER), &format!("trip:d:{}:0:50", out.id))
        .await;
    assert!(
        stale.contains("Recorded") || stale.contains("changed"),
        "{stale}"
    );
    let view = r.service.get(&r.workspace, &t.id).await.unwrap();
    assert_eq!(line(&view, Leg::Outbound).delivered, 50);
}

#[tokio::test]
async fn another_users_button_finds_nothing() {
    let r = rig(true).await;
    let t = allocated(&r).await;
    let out = line(&t, Leg::Outbound);
    let said = r
        .actions
        .press(DiscordUserId::new(7), &format!("trip:c:{}:0:50", out.id))
        .await;
    assert!(said.contains("not found"), "{said}");
    let view = r.service.get(&r.workspace, &t.id).await.unwrap();
    assert_eq!(line(&view, Leg::Outbound).collected, 0);
}

#[tokio::test]
async fn paused_dispatch_keeps_manifest_and_custody_history() {
    let r = rig(true).await;
    let t = allocated(&r).await;
    let out = line(&t, Leg::Outbound);
    r.service
        .collect(&r.workspace, &out.id, 0, 50, Channel::Web)
        .await
        .unwrap();

    // Same database with dispatch switched off, as after a rollback of the setting.
    let paused = TripService::new(
        TripStore::new(r.db.clone()),
        Arc::new(inventory::ReservationService::new(
            inventory::SqliteInventoryStore::new(r.db.clone()),
            Arc::new(ManualClock::new(UnixMillis(NOW))),
            true,
        )),
        Arc::new(Catalog),
        Arc::new(Catalog),
        r.stock.clone(),
        Arc::new(ManualClock::new(UnixMillis(NOW))),
        TripSettings {
            exit_stale_after: Duration::from_secs(240 * 60),
            dispatch_enabled: false,
        },
    );
    let view = paused.get(&r.workspace, &t.id).await.unwrap();
    assert_eq!(view.lines.len(), 2);
    assert_eq!(line(&view, Leg::Outbound).collected, 50);
    assert!(!view.history.is_empty());
    assert!(!view.dispatch_enabled);
    let refused = paused
        .create(
            &r.workspace,
            NewTrip {
                name: "New".into(),
                origin_label: "A".into(),
                destination_label: "B".into(),
            },
        )
        .await;
    assert!(matches!(refused, Err(TripError::Paused)), "{refused:?}");
    // Goods already moved can still be delivered, in parts.
    let delivered = paused
        .deliver(&r.workspace, &out.id, 0, 20, Channel::Web)
        .await
        .unwrap();
    assert_eq!(line(&delivered, Leg::Outbound).delivered, 20);
}

#[tokio::test]
async fn the_workspace_eraser_removes_every_trip_row() {
    let r = rig(true).await;
    allocated(&r).await;
    let eraser = TripEraser::new(TripStore::new(r.db.clone()));
    let removed = eraser.erase_workspace(&r.workspace).await.unwrap();
    assert!(removed > 0);
    for table in [
        "logistics_trips",
        "logistics_holds",
        "logistics_lines",
        "logistics_events",
    ] {
        let (n,): (i64,) =
            sqlx::query_as(sqlx::AssertSqlSafe(format!("SELECT COUNT(*) FROM {table}")))
                .fetch_one(r.db.pool())
                .await
                .unwrap();
        assert_eq!(n, 0, "{table}");
    }
}
