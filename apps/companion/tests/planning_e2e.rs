//! P08 acceptance across the real modules over PostgreSQL (`TEST_POSTGRES_URL`): one product that
//! needs a PI input from a colony and a purchased input yields one pickup and one shopping
//! requirement; a missed pickup is flagged and replanned only on request; the return trip is
//! reconciled once; the install consumes the inputs once; only delivered surplus is exported;
//! replaying and editing never cancels a committed trip. Inventory, industry, colonies and
//! logistics are the real services; planning reaches them through kernel ports.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use colonies::model::{Extractor, Pin, Role, Route};
use colonies::{ColoniesService, ColoniesStore, Layout, SchematicBook};
use companion::planning_adapters::TripDeliveryReader;
use futures_util::future::BoxFuture;
use industry::{IndustryService, IndustrySettings, IndustryStore};
use kernel::{
    BlueprintKind, CatalogLookup, Channel, EveCharacterId, ExceptionKind, GoalEdit, GoalView,
    HoldSpec, IndustryConsole as _, ItemHit, Leg, LinePolicy, LineSpec, ManualClock, NewBlueprint,
    NewGoal, NewLine, NewPlan, NewTrip, PlanningConsole as _, PlanningError, PortError, RegionHit,
    RegionId, StationHit, StockConsole as _, StockSource, SuggestionKind, SuggestionStatus,
    TripPhase, TypeId, TypeVolumes, UnixMillis, Volume, WorkspaceId,
};
use logistics::{TripService, TripSettings, TripStore};
use planning::{PlanningService, PlanningSettings, PlanningStore};
use platform_storage::testing::TestDb;

const NOW: i64 = 1_800_000_000_000;
const HOUR: i64 = 3_600_000;
const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const CHARACTER: u64 = 2_112_625_428;
const PLANET: u64 = 40_000_001;
const HOME: u64 = 60_003_760;
/// The planetary input the colony extracts.
const PI: u32 = 2268;
/// The input the pilot buys.
const BOUGHT: u32 = 34;
const PRODUCT: u32 = 1230;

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
        Box::pin(async move { Ok(Some(format!("Item {}", t.get()))) })
    }
    fn region_name(&self, _r: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async { Ok(None) })
    }
    fn station(&self, id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        Box::pin(async move {
            Ok((id == HOME).then(|| StationHit {
                station_id: HOME,
                name: "Home".to_owned(),
                region_id: RegionId::new(10_000_002),
            }))
        })
    }
}

impl TypeVolumes for Catalog {
    fn volume(&self, _t: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>> {
        Box::pin(async { Ok(Some(Volume(10_000))) })
    }
}

fn layout() -> Layout {
    Layout {
        character: EveCharacterId::new(CHARACTER),
        planet_id: PLANET,
        planet_type: "barren".into(),
        solar_system_id: 30_000_001,
        upgrade_level: 4,
        last_update: UnixMillis(NOW - HOUR),
        pins: vec![
            Pin {
                pin_id: 1,
                type_id: TypeId::new(2848),
                role: Role::Extractor(Extractor {
                    product: Some(TypeId::new(PI)),
                    cycle_secs: 1800,
                    qty_per_cycle: 100,
                    heads: 4,
                    install: Some(UnixMillis(NOW - HOUR)),
                    expiry: Some(UnixMillis(NOW + 3 * HOUR)),
                }),
                contents: None,
            },
            Pin {
                pin_id: 2,
                type_id: TypeId::new(2473),
                role: Role::Other,
                contents: Some(vec![(TypeId::new(PI), 300)]),
            },
        ],
        routes: vec![Route {
            route_id: 10,
            source: 1,
            destination: 2,
            content_type: TypeId::new(PI),
            quantity: 100,
        }],
    }
}

struct Stack {
    t: TestDb,
    w: WorkspaceId,
    clock: Arc<ManualClock>,
    stock: Arc<inventory::StockService>,
    trips: Arc<TripService>,
    industry: Arc<IndustryService>,
    planning: PlanningService,
}

fn planning_over(
    t: &TestDb,
    clock: &Arc<ManualClock>,
    reservations: Arc<inventory::ReservationService>,
    colonies: Arc<ColoniesService>,
    industry: Arc<IndustryService>,
    trips: Arc<TripService>,
    suggestions_enabled: bool,
) -> PlanningService {
    PlanningService::new(
        PlanningStore::new(t.db.clone()),
        reservations,
        colonies.clone(),
        colonies,
        industry,
        Arc::new(TripDeliveryReader::new(trips)),
        clock.clone(),
        PlanningSettings {
            suggestions_enabled,
        },
    )
}

async fn stack() -> Stack {
    let t = TestDb::migrated().await;
    let w: WorkspaceId = WS.parse().unwrap();
    sqlx::query(
        "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
    )
    .bind(WS)
    .execute(t.db.pool())
    .await
    .unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let inv_store = inventory::InventoryStore::new(t.db.clone());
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
    let trips = Arc::new(TripService::new(
        TripStore::new(t.db.clone()),
        reservations.clone(),
        Arc::new(Catalog),
        Arc::new(Catalog),
        stock.clone(),
        clock.clone(),
        TripSettings {
            exit_stale_after: Duration::from_secs(240 * 60),
            dispatch_enabled: true,
        },
    ));
    let industry = Arc::new(IndustryService::new(
        IndustryStore::new(t.db.clone()),
        reservations.clone(),
        clock.clone(),
        IndustrySettings {
            plans_enabled: true,
        },
    ));
    let store = ColoniesStore::new(t.db.clone());
    store
        .commit_layouts(
            &w,
            EveCharacterId::new(CHARACTER),
            &[layout()],
            UnixMillis(NOW),
            UnixMillis(NOW),
        )
        .await
        .unwrap();
    let colonies = Arc::new(ColoniesService::new(
        store,
        Arc::new(SchematicBook::default()),
        clock.clone(),
        true,
        Duration::from_secs(6 * 3_600),
    ));
    let planning = planning_over(
        &t,
        &clock,
        reservations,
        colonies,
        industry.clone(),
        trips.clone(),
        true,
    );
    Stack {
        t,
        w,
        clock,
        stock,
        trips,
        industry,
        planning,
    }
}

fn goal() -> NewGoal {
    NewGoal {
        name: "Build".into(),
        product_type_id: TypeId::new(PRODUCT),
        units: 3,
        source: StockSource::Manual,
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

fn open(g: &GoalView, kind: SuggestionKind) -> kernel::SuggestionView {
    let found: Vec<_> = g
        .suggestions
        .iter()
        .filter(|s| s.kind == kind && s.status == SuggestionStatus::Open)
        .collect();
    assert_eq!(found.len(), 1, "{:?}", g.suggestions);
    found[0].clone()
}

fn line(g: &GoalView, t: u32) -> kernel::LinePosition {
    g.lines
        .iter()
        .find(|l| l.type_id == TypeId::new(t))
        .unwrap()
        .clone()
}

async fn count(s: &Stack, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql)
        .fetch_one(s.t.db.pool())
        .await
        .unwrap()
}

/// A trip with one hold.
async fn trip(s: &Stack) -> kernel::TripView {
    let t = s
        .trips
        .create(
            &s.w,
            NewTrip {
                name: "Return".into(),
                origin_label: "Jita".into(),
                destination_label: "Home".into(),
            },
        )
        .await
        .unwrap();
    s.trips
        .add_hold(
            &s.w,
            &t.id,
            t.version,
            HoldSpec {
                name: "Cargo".into(),
                capacity_micro_m3: 100_000_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap()
}

async fn add_return(
    s: &Stack,
    t: &kernel::TripView,
    type_id: u32,
    quantity: u64,
    reference: &str,
) -> kernel::TripView {
    s.trips
        .add_line(
            &s.w,
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Return,
                hold_id: t.holds[0].id.clone(),
                type_id: TypeId::new(type_id),
                quantity,
                source: None,
                requirement_ref: reference.into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap()
}

fn trip_line(t: &kernel::TripView, type_id: u32) -> kernel::LineView {
    t.lines
        .iter()
        .find(|l| l.type_id == TypeId::new(type_id))
        .unwrap()
        .clone()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_planner_acceptance_scenario_across_the_real_modules() {
    let s = stack().await;
    let w = &s.w;

    // One pickup and one shopping requirement, and the planner reserves nothing.
    let g = s.planning.create_goal(w, goal()).await.unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    let pickup = open(&g, SuggestionKind::Pickup);
    let shop = open(&g, SuggestionKind::Shopping);
    assert_eq!((pickup.type_id, pickup.quantity), (TypeId::new(PI), 100));
    assert_eq!((shop.type_id, shop.quantity), (TypeId::new(BOUGHT), 50));
    assert_eq!(g.suggestions.len(), 2);
    assert_eq!(
        (line(&g, PI).needed_now, line(&g, PI).expected_locally),
        (0, 100)
    );
    assert_eq!(
        count(&s, "SELECT count(*) FROM inventory_reservations").await,
        0
    );
    s.planning.commit(w, &pickup.id).await.unwrap();
    s.planning.commit(w, &shop.id).await.unwrap();

    // The shopping requirement rides on a return trip line.
    let t = trip(&s).await;
    let t = add_return(&s, &t, BOUGHT, 50, &shop.requirement_ref).await;

    // The pickup is missed: the extractor expires and nothing is collected.
    s.clock
        .advance(Duration::from_millis(u64::try_from(4 * HOUR).unwrap()));
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    assert!(g
        .exceptions
        .iter()
        .any(|e| e.kind == ExceptionKind::MissedPickup));
    assert!(line(&g, PI).blocked);
    for _ in 0..3 {
        assert_eq!(
            s.planning.refresh(w, &g.id).await.unwrap().suggestions,
            g.suggestions
        );
    }
    // Replan is explicit: the PI line is now bought.
    let g = s
        .planning
        .replan(w, &g.id, g.version, line(&g, PI).line_no, LinePolicy::Buy)
        .await
        .unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    let rebuy = g
        .suggestions
        .iter()
        .find(|x| x.type_id == TypeId::new(PI) && x.kind == SuggestionKind::Shopping)
        .unwrap()
        .clone();
    assert_eq!(
        (rebuy.status, rebuy.quantity, rebuy.line_revision),
        (SuggestionStatus::Open, 100, 2)
    );
    s.planning.commit(w, &rebuy.id).await.unwrap();
    let t = add_return(&s, &t, PI, 100, &rebuy.requirement_ref).await;

    // Reconcile the return trip: part delivered, replayed, then complete.
    let bought_line = trip_line(&t, BOUGHT);
    let pi_line = trip_line(&t, PI);
    for l in [&bought_line, &pi_line] {
        s.trips
            .collect(w, &l.id, 0, l.quantity, Channel::Web)
            .await
            .unwrap();
    }
    s.trips
        .deliver(w, &bought_line.id, 0, 30, Channel::Web)
        .await
        .unwrap();
    for _ in 0..3 {
        let g = s.planning.refresh(w, &g.id).await.unwrap();
        assert_eq!(
            (line(&g, BOUGHT).received, line(&g, BOUGHT).still_to_buy),
            (30, 20)
        );
    }
    s.trips
        .deliver(w, &bought_line.id, 30, 50, Channel::Web)
        .await
        .unwrap();
    s.trips
        .deliver(w, &pi_line.id, 0, 100, Channel::Web)
        .await
        .unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    assert_eq!(
        (line(&g, BOUGHT).received, line(&g, BOUGHT).still_to_buy),
        (50, 0)
    );
    assert_eq!((line(&g, PI).received, line(&g, PI).still_to_buy), (100, 0));
    assert!(g
        .exceptions
        .iter()
        .all(|e| e.kind == ExceptionKind::MissedPickup));
    assert_eq!(
        s.trips.get(w, &t.id).await.unwrap().phase,
        TripPhase::Reconciled
    );

    // The goods are now stock the pilot recorded; an industry plan reserves them.
    s.stock
        .add_manual(w, HOME, TypeId::new(PI), 100)
        .await
        .unwrap();
    s.stock
        .add_manual(w, HOME, TypeId::new(BOUGHT), 50)
        .await
        .unwrap();
    let bp = s
        .industry
        .add_blueprint(
            w,
            NewBlueprint {
                blueprint_type_id: TypeId::new(PRODUCT + 1),
                product_type_id: TypeId::new(PRODUCT),
                product_per_run: 2,
                kind: BlueprintKind::Original,
                runs_remaining: None,
                me_level: 0,
                te_level: 0,
                owner: None,
                recipe_version: "test".into(),
                materials: vec![(TypeId::new(PI), 50), (TypeId::new(BOUGHT), 25)],
            },
        )
        .await
        .unwrap();
    let plan = s
        .industry
        .create_plan(
            w,
            NewPlan {
                blueprint_id: bp.id,
                name: "Job".into(),
                runs: 2,
                facility_modifiers_bp: vec![],
                install_fee: None,
                source: StockSource::Manual,
                location_id: HOME,
            },
        )
        .await
        .unwrap();
    let g = s
        .planning
        .link_plan(w, &g.id, g.version, &plan.id)
        .await
        .unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    assert!(!g.inputs_consumed);
    assert_eq!(
        (line(&g, PI).needed_now, line(&g, PI).still_to_buy),
        (100, 0)
    );

    // Install: the inputs are consumed once, however often the planner looks.
    let plan = s
        .industry
        .install(w, &plan.id, plan.version, UnixMillis(NOW + 12 * HOUR))
        .await
        .unwrap();
    for _ in 0..3 {
        let g = s.planning.refresh(w, &g.id).await.unwrap();
        assert!(g.inputs_consumed);
        assert!(g
            .lines
            .iter()
            .all(|l| l.needed_now + l.expected_locally + l.still_to_buy == 0));
    }
    // Finished but undelivered output is not surplus.
    s.clock
        .advance(Duration::from_millis(u64::try_from(8 * HOUR).unwrap()));
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    assert_eq!((g.delivered_output, g.surplus_exportable), (None, 0));
    assert_eq!(
        s.planning
            .export_surplus(w, &g.id, 1, "x1")
            .await
            .unwrap_err(),
        PlanningError::Exceeds { available: 0 }
    );
    // Delivered: 4 made for a goal of 3, so exactly one unit can be exported.
    s.industry.deliver(w, &plan.id, 4).await.unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    assert_eq!((g.delivered_output, g.surplus_exportable), (Some(4), 1));
    let g = s.planning.export_surplus(w, &g.id, 1, "x1").await.unwrap();
    assert_eq!((g.exported, g.surplus_exportable), (1, 0));
    assert_eq!(
        s.planning
            .export_surplus(w, &g.id, 1, "x2")
            .await
            .unwrap_err(),
        PlanningError::Exceeds { available: 0 }
    );
    // Nothing the planner did ever cancelled a trip.
    assert_ne!(
        s.trips.get(w, &t.id).await.unwrap().phase,
        TripPhase::Cancelled
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn replaying_and_editing_never_cancels_a_committed_trip() {
    let s = stack().await;
    let w = &s.w;
    let g = s.planning.create_goal(w, goal()).await.unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    let shop = open(&g, SuggestionKind::Shopping);
    s.planning.commit(w, &shop.id).await.unwrap();
    let t = trip(&s).await;
    let t = add_return(&s, &t, BOUGHT, 50, &shop.requirement_ref).await;

    for _ in 0..3 {
        s.planning.refresh(w, &g.id).await.unwrap();
    }
    let g = s.planning.overview(w).await.unwrap().goals.remove(0);
    let edited = s
        .planning
        .edit_goal(
            w,
            &g.id,
            g.version,
            GoalEdit {
                name: "Build".into(),
                units: 3,
                lines: vec![LineSpec {
                    type_id: TypeId::new(BOUGHT),
                    quantity: 80,
                    policy: LinePolicy::Buy,
                }],
            },
        )
        .await
        .unwrap();
    for _ in 0..3 {
        s.planning.refresh(w, &g.id).await.unwrap();
    }
    let committed = edited.suggestions.iter().find(|x| x.id == shop.id).unwrap();
    assert_eq!(
        (committed.status, committed.quantity),
        (SuggestionStatus::Committed, 50)
    );
    assert!(edited
        .exceptions
        .iter()
        .any(|e| e.kind == ExceptionKind::CommittedOutdated));
    let after = s.trips.get(w, &t.id).await.unwrap();
    assert_ne!(after.phase, TripPhase::Cancelled);
    assert_eq!(trip_line(&after, BOUGHT).quantity, 50);
    assert_eq!(after.version, t.version, "the trip was not touched at all");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn suggestions_can_be_switched_off_without_touching_goals_or_trips() {
    let s = stack().await;
    let w = &s.w;
    let g = s.planning.create_goal(w, goal()).await.unwrap();
    let g = s.planning.refresh(w, &g.id).await.unwrap();
    let shop = open(&g, SuggestionKind::Shopping);
    s.planning.commit(w, &shop.id).await.unwrap();
    let t = trip(&s).await;
    add_return(&s, &t, BOUGHT, 50, &shop.requirement_ref).await;

    let reservations = Arc::new(inventory::ReservationService::new(
        inventory::InventoryStore::new(s.t.db.clone()),
        s.clock.clone(),
        true,
    ));
    let colonies = Arc::new(ColoniesService::new(
        ColoniesStore::new(s.t.db.clone()),
        Arc::new(SchematicBook::default()),
        s.clock.clone(),
        true,
        Duration::from_secs(6 * 3_600),
    ));
    let off = planning_over(
        &s.t,
        &s.clock,
        reservations,
        colonies,
        s.industry.clone(),
        s.trips.clone(),
        false,
    );
    let g = off.refresh(w, &g.id).await.unwrap();
    assert!(g
        .suggestions
        .iter()
        .all(|x| x.status != SuggestionStatus::Open));
    assert_eq!(
        g.suggestions
            .iter()
            .filter(|x| x.status == SuggestionStatus::Committed)
            .count(),
        1
    );
    assert!(!off.overview(w).await.unwrap().suggestions_enabled);
    assert_eq!(
        line(&g, BOUGHT).still_to_buy,
        50,
        "positions are still computed"
    );
    assert_eq!(s.trips.get(w, &t.id).await.unwrap().lines.len(), 1);
}
