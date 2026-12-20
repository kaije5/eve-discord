//! P05 acceptance over real PostgreSQL (`TEST_POSTGRES_URL`) and the real inventory module: a manual trip is planned,
//! allocated, collected from Discord, delivered from the "web" console path with the same state,
//! a repeated confirmation changes nothing, dispatch is paused while the manifest and custody
//! history stay, and the workspace eraser removes the lot. No Redis is involved: trips live only
//! in PostgreSQL, so losing Redis cannot change them. The last tests race several service instances,
//! each on a pool of its own like separate processes, for the last units of stock.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    CatalogLookup, Channel, DiscordUserId, DiscordWorkspaces, EventKind, GroupKey, HoldSpec,
    ItemHit, Leg, ManualClock, NewLine, NewTrip, PortError, RegionHit, RegionId, StationHit,
    StockConsole as _, StockSource, TripError, TripPhase, TypeId, TypeVolumes, UnixMillis, Volume,
    WorkspaceDataEraser as _, WorkspaceId,
};
use logistics::{TripActions, TripEraser, TripService, TripSettings, TripStore};
use platform_storage::testing::TestDb;
use platform_storage::Database;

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

/// The one Discord user of the tests and the workspace they own.
struct Users(WorkspaceId);

impl DiscordWorkspaces for Users {
    fn workspace_of(&self, user: DiscordUserId) -> BoxFuture<'_, Option<WorkspaceId>> {
        Box::pin(async move { (user == DiscordUserId::new(USER)).then(|| self.0.clone()) })
    }
}

struct Rig {
    t: TestDb,
    db: Database,
    clock: Arc<ManualClock>,
    workspace: WorkspaceId,
    users: Arc<Users>,
    stock: Arc<inventory::StockService>,
    service: Arc<TripService>,
    actions: TripActions,
}

fn settings(dispatch_enabled: bool) -> TripSettings {
    TripSettings {
        exit_stale_after: Duration::from_secs(240 * 60),
        dispatch_enabled,
    }
}

/// A trip service and stock service on `db`, as one process would build them.
fn services(
    db: &Database,
    clock: &Arc<ManualClock>,
    users: &Arc<Users>,
    dispatch_enabled: bool,
) -> (Arc<inventory::StockService>, Arc<TripService>) {
    let inv_store = inventory::InventoryStore::new(db.clone());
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
            clock.clone(),
            settings(dispatch_enabled),
        )
        .with_discord(users.clone()),
    );
    (stock, service)
}

async fn rig(dispatch_enabled: bool) -> Rig {
    let t = TestDb::migrated().await;
    let db = t.db.clone();
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let workspace: WorkspaceId = "c0ffee00c0ffee00c0ffee00c0ffee00".parse().unwrap();
    sqlx::query(
        "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
    )
    .bind(workspace.as_str())
    .execute(db.pool())
    .await
    .unwrap();
    let users = Arc::new(Users(workspace.clone()));
    let (stock, service) = services(&db, &clock, &users, dispatch_enabled);
    let actions = TripActions::new(service.clone(), users.clone());
    Rig {
        t,
        db,
        clock,
        workspace,
        users,
        stock,
        service,
        actions,
    }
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
            inventory::InventoryStore::new(r.db.clone()),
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
#[ignore = "needs TEST_POSTGRES_URL"]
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

// ---- concurrency over real PostgreSQL ----------------------------------------------------------
//
// Every contender is a separate service on its own pool (`TestDb::another`), so the in-process
// lock of one `TripService` cannot serialize them: only the database does, as with two processes.

use tokio::sync::Barrier;

/// A service instance on a pool of its own.
async fn another(r: &Rig) -> (Arc<inventory::StockService>, Arc<TripService>, TripActions) {
    let db = r.t.another().await;
    let (stock, service) = services(&db, &r.clock, &r.users, true);
    let actions = TripActions::new(service.clone(), r.users.clone());
    (stock, service, actions)
}

async fn count(r: &Rig, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql)
        .fetch_one(r.db.pool())
        .await
        .unwrap()
}

async fn reserved_units(r: &Rig) -> i64 {
    count(
        r,
        "SELECT COALESCE(SUM(quantity), 0)::BIGINT FROM inventory_reservations WHERE state = 'active'",
    )
    .await
}

async fn reservation_state(r: &Rig, id: &str) -> String {
    sqlx::query_scalar("SELECT state FROM inventory_reservations WHERE reservation_id = $1")
        .bind(id)
        .fetch_one(r.db.pool())
        .await
        .unwrap()
}

/// An empty trip with one hold and one outbound line of `quantity` drawn from manual stock.
async fn planned(r: &Rig, name: &str, quantity: u64) -> kernel::TripView {
    let w = &r.workspace;
    let t = r
        .service
        .create(
            w,
            NewTrip {
                name: name.into(),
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
                capacity_micro_m3: 100_000_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    r.service
        .add_line(
            w,
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Outbound,
                hold_id: t.holds[0].id.clone(),
                type_id: TypeId::new(TRITANIUM),
                quantity,
                source: Some(source()),
                requirement_ref: "manual".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn trips_allocating_the_last_units_at_once_reserve_each_unit_for_one_trip() {
    let r = rig(true).await;
    r.stock
        .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 10)
        .await
        .unwrap();
    // Six trips of 4 units against 10: the add-line check only sees its own trip, so all six
    // are planned; the atomic reservation at allocation decides.
    let mut trips = Vec::new();
    for i in 0..6 {
        trips.push(planned(&r, &format!("run {i}"), 4).await);
    }
    let barrier = Arc::new(Barrier::new(trips.len()));
    let mut tasks = Vec::new();
    for t in &trips {
        let (_, service, _) = another(&r).await;
        let (barrier, w, id, version) = (
            barrier.clone(),
            r.workspace.clone(),
            t.id.clone(),
            t.version,
        );
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            service.allocate(&w, &id, version).await
        }));
    }
    let (mut won, mut refused) = (0, 0);
    for task in tasks {
        match task.await.unwrap() {
            Ok(view) => {
                assert_eq!(view.phase, TripPhase::Allocated);
                won += 1;
            }
            Err(TripError::Insufficient { .. }) => refused += 1,
            Err(other) => panic!("unexpected allocation failure: {other:?}"),
        }
    }
    assert_eq!((won, refused), (2, 4), "10 units hold two loads of 4");
    assert_eq!(reserved_units(&r).await, 8);
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM logistics_lines WHERE reservation_id IS NOT NULL"
        )
        .await,
        2
    );
    // The losers left nothing behind to release later.
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM logistics_pending_releases").await,
        0
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_same_trip_allocated_twice_at_once_reserves_once() {
    let r = rig(true).await;
    r.stock
        .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 100)
        .await
        .unwrap();
    let t = planned(&r, "double click", 50).await;
    let barrier = Arc::new(Barrier::new(4));
    let mut tasks = Vec::new();
    for _ in 0..4 {
        let (_, service, _) = another(&r).await;
        let (barrier, w, id, version) = (
            barrier.clone(),
            r.workspace.clone(),
            t.id.clone(),
            t.version,
        );
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            service.allocate(&w, &id, version).await
        }));
    }
    let mut won = 0;
    for task in tasks {
        match task.await.unwrap() {
            Ok(_) => won += 1,
            Err(TripError::Conflict) => {}
            Err(other) => panic!("unexpected allocation failure: {other:?}"),
        }
    }
    assert_eq!(won, 1, "the version guard lets one copy through");
    assert_eq!(reserved_units(&r).await, 50);
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM inventory_reservations WHERE state = 'active'"
        )
        .await,
        1
    );
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM logistics_pending_releases").await,
        0
    );
    let events = count(
        &r,
        "SELECT COUNT(*) FROM logistics_events WHERE kind = 'allocated'",
    )
    .await;
    assert_eq!(events, 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn duplicate_web_and_discord_collections_count_once_and_consume_once() {
    let r = rig(true).await;
    let t = allocated(&r).await;
    let out = line(&t, Leg::Outbound);
    let reservation: String =
        sqlx::query_scalar("SELECT reservation_id FROM logistics_lines WHERE line_id = $1")
            .bind(&out.id)
            .fetch_one(r.db.pool())
            .await
            .unwrap();

    let barrier = Arc::new(Barrier::new(8));
    let mut tasks = Vec::new();
    for i in 0..8 {
        let (_, service, actions) = another(&r).await;
        let (barrier, w, line_id) = (barrier.clone(), r.workspace.clone(), out.id.clone());
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            if i % 2 == 0 {
                service
                    .collect(&w, &line_id, 0, 50, Channel::Web)
                    .await
                    .map(|_| ())
            } else {
                let said = actions
                    .press(DiscordUserId::new(USER), &format!("trip:c:{line_id}:0:50"))
                    .await;
                assert!(said.contains("50 of 50"), "{said}");
                Ok(())
            }
        }));
    }
    for task in tasks {
        task.await.unwrap().unwrap();
    }
    let view = r.service.get(&r.workspace, &t.id).await.unwrap();
    assert_eq!(line(&view, Leg::Outbound).collected, 50);
    assert_eq!(
        view.history
            .iter()
            .filter(|e| e.kind == EventKind::Collected)
            .count(),
        1,
        "the step is recorded once"
    );
    assert_eq!(reservation_state(&r, &reservation).await, "consumed");
    assert_eq!(reserved_units(&r).await, 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn partial_deliveries_race_without_losing_or_double_counting_goods() {
    let r = rig(true).await;
    let t = allocated(&r).await;
    let out = line(&t, Leg::Outbound);
    r.service
        .collect(&r.workspace, &out.id, 0, 50, Channel::Web)
        .await
        .unwrap();

    // The same partial delivery sent from four places counts once.
    let barrier = Arc::new(Barrier::new(4));
    let mut tasks = Vec::new();
    for _ in 0..4 {
        let (_, service, _) = another(&r).await;
        let (barrier, w, id) = (barrier.clone(), r.workspace.clone(), out.id.clone());
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            service.deliver(&w, &id, 0, 20, Channel::Web).await
        }));
    }
    for task in tasks {
        task.await.unwrap().unwrap();
    }
    let view = r.service.get(&r.workspace, &t.id).await.unwrap();
    assert_eq!(line(&view, Leg::Outbound).delivered, 20);
    assert_eq!(
        view.history
            .iter()
            .filter(|e| e.kind == EventKind::Delivered)
            .count(),
        1
    );

    // Two different next steps from the same view: one wins, the other is told it changed.
    let barrier = Arc::new(Barrier::new(3));
    let mut tasks = Vec::new();
    for (target, lost) in [(30u64, false), (50, false), (45, true)] {
        let (_, service, _) = another(&r).await;
        let (barrier, w, id) = (barrier.clone(), r.workspace.clone(), out.id.clone());
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            if lost {
                // Delivered stays 20; 25 more could be lost, but not on top of the others.
                service.resolve(&w, &id, 0, 25, true, Channel::Web).await
            } else {
                service.deliver(&w, &id, 20, target, Channel::Web).await
            }
        }));
    }
    let mut results = Vec::new();
    for task in tasks {
        results.push(task.await.unwrap());
    }
    for result in &results {
        assert!(
            result.is_ok() || matches!(result, Err(TripError::Conflict | TripError::Invalid(_))),
            "{result:?}"
        );
    }
    let view = r.service.get(&r.workspace, &t.id).await.unwrap();
    let l = line(&view, Leg::Outbound);
    assert!(
        l.delivered + l.returned + l.lost <= l.collected,
        "custody never exceeds what was collected: {l:?}"
    );
    // The constraint is also enforced by the database itself.
    let total: i64 = count(
        &r,
        "SELECT (delivered + returned + lost - collected)::BIGINT FROM logistics_lines WHERE leg = 'outbound'",
    )
    .await;
    assert!(total <= 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancelling_while_collecting_never_consumes_stock_without_custody() {
    let r = rig(true).await;
    r.stock
        .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 1_000)
        .await
        .unwrap();
    for round in 0..8 {
        let t = planned(&r, &format!("race {round}"), 50).await;
        let t = r
            .service
            .allocate(&r.workspace, &t.id, t.version)
            .await
            .unwrap();
        let out = line(&t, Leg::Outbound);
        let reservation: String =
            sqlx::query_scalar("SELECT reservation_id FROM logistics_lines WHERE line_id = $1")
                .bind(&out.id)
                .fetch_one(r.db.pool())
                .await
                .unwrap();
        let (_, collector, _) = another(&r).await;
        let (_, canceller, _) = another(&r).await;
        let barrier = Arc::new(Barrier::new(2));
        let (b1, b2) = (barrier.clone(), barrier);
        let (w1, w2) = (r.workspace.clone(), r.workspace.clone());
        let (line_id, trip_id, version) = (out.id.clone(), t.id.clone(), t.version);
        let collect = tokio::spawn(async move {
            b1.wait().await;
            collector.collect(&w1, &line_id, 0, 50, Channel::Web).await
        });
        let cancel = tokio::spawn(async move {
            b2.wait().await;
            canceller.cancel(&w2, &trip_id, version).await
        });
        let (collected, cancelled) = (collect.await.unwrap(), cancel.await.unwrap());
        // Settle whatever release the cancel left pending, as the recovery job does.
        r.service.recover_pending_releases().await.unwrap();

        let view = r.service.get(&r.workspace, &t.id).await.unwrap();
        let n = line(&view, Leg::Outbound).collected;
        let state = reservation_state(&r, &reservation).await;
        match (n, state.as_str()) {
            // The goods were taken: the stock is consumed, whatever the cancel did.
            (50, "consumed") => {}
            // The cancel won: nothing was taken and the stock is free again.
            (0, "released") => {
                assert!(
                    collected.is_err(),
                    "collect cannot succeed after the cancel"
                );
            }
            other => panic!(
                "inconsistent end state {other:?} (collect {collected:?}, cancel {cancelled:?})"
            ),
        }
    }
    // Every released reservation freed its units; consumed ones left the stock.
    assert_eq!(reserved_units(&r).await, 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pending_releases_run_once_when_two_recoveries_race() {
    let r = rig(true).await;
    r.stock
        .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 100)
        .await
        .unwrap();
    // Leave the release pending by pausing the inventory port: queue it directly.
    let t = planned(&r, "release", 60).await;
    let t = r
        .service
        .allocate(&r.workspace, &t.id, t.version)
        .await
        .unwrap();
    let reservation: String = sqlx::query_scalar("SELECT reservation_id FROM logistics_lines")
        .fetch_one(r.db.pool())
        .await
        .unwrap();
    sqlx::query(
        "INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, $2)",
    )
    .bind(r.workspace.as_str())
    .bind(&reservation)
    .execute(r.db.pool())
    .await
    .unwrap();
    assert_eq!(reserved_units(&r).await, 60);
    let _ = t;

    let barrier = Arc::new(Barrier::new(4));
    let mut tasks = Vec::new();
    for _ in 0..4 {
        let (_, service, _) = another(&r).await;
        let barrier = barrier.clone();
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            service.recover_pending_releases().await
        }));
    }
    for task in tasks {
        task.await.unwrap().unwrap();
    }
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM logistics_pending_releases").await,
        0
    );
    assert_eq!(reservation_state(&r, &reservation).await, "released");
    assert_eq!(reserved_units(&r).await, 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn account_erasure_racing_trip_writes_leaves_no_rows_behind() {
    for _ in 0..3 {
        let r = rig(true).await;
        r.stock
            .add_manual(&r.workspace, JITA, TypeId::new(TRITANIUM), 500)
            .await
            .unwrap();
        let t = allocated_with(&r).await;
        let out = line(&t, Leg::Outbound);

        let barrier = Arc::new(Barrier::new(6));
        let mut writers = Vec::new();
        for i in 0..4 {
            let (_, service, _) = another(&r).await;
            let (barrier, w, id, line_id, version) = (
                barrier.clone(),
                r.workspace.clone(),
                t.id.clone(),
                out.id.clone(),
                t.version,
            );
            writers.push(tokio::spawn(async move {
                barrier.wait().await;
                match i {
                    0 => service.collect(&w, &line_id, 0, 50, Channel::Web).await,
                    1 => service.cancel(&w, &id, version).await,
                    2 => service.get(&w, &id).await,
                    _ => service.allocate(&w, &id, version).await,
                }
            }));
        }
        let eraser_db = r.t.another().await;
        let (w, b) = (r.workspace.clone(), barrier.clone());
        let erase = tokio::spawn(async move {
            b.wait().await;
            // The order account deletion uses: each module erases its rows, then the owner row.
            let trips = TripEraser::new(TripStore::new(eraser_db.clone()));
            trips.erase_workspace(&w).await.unwrap();
            let stock =
                inventory::InventoryEraser::new(inventory::InventoryStore::new(eraser_db.clone()));
            stock.erase_workspace(&w).await.unwrap();
            sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
                .bind(w.as_str())
                .execute(eraser_db.pool())
                .await
                .unwrap();
        });
        let b = barrier.clone();
        let (_, service, _) = another(&r).await;
        let w = r.workspace.clone();
        let late = tokio::spawn(async move {
            b.wait().await;
            service.list(&w).await
        });
        for writer in writers {
            // A writer may win, lose to the erase, or find the trip gone: it must not panic.
            let _ = writer.await.unwrap();
        }
        let _ = late.await.unwrap();
        erase.await.unwrap();
        r.service.recover_pending_releases().await.unwrap();
        for table in [
            "accounts_workspaces",
            "logistics_trips",
            "logistics_holds",
            "logistics_lines",
            "logistics_events",
            "logistics_pending_releases",
            "inventory_manual_stock",
            "inventory_reservations",
        ] {
            let n: i64 =
                sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT COUNT(*) FROM {table}")))
                    .fetch_one(r.db.pool())
                    .await
                    .unwrap();
            assert_eq!(n, 0, "{table} kept rows of the erased workspace");
        }
    }
}

/// An allocated trip (50 outbound against the stock the caller added), without extra setup.
async fn allocated_with(r: &Rig) -> kernel::TripView {
    let t = planned(r, "erase race", 50).await;
    r.service
        .allocate(&r.workspace, &t.id, t.version)
        .await
        .unwrap()
}
