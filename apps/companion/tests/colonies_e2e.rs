//! P06 acceptance across modules: a forecast, a proposal and a confirmed pickup never become
//! stock or a reservation in the real inventory, over real PostgreSQL (`TEST_POSTGRES_URL`).
//! Stock appears only when inventory itself is told: an asset sync or a manual entry.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use colonies::model::{Extractor, Pin, Role, Route};
use colonies::{ColoniesService, ColoniesStore, Layout, SchematicBook};
use kernel::{
    ColoniesConsole as _, EveCharacterId, GroupKey, InventoryReservations as _, ManualClock,
    ReservationError, ReserveRequest, StockSource, TypeId, UnixMillis, WorkspaceId,
};
use platform_storage::testing::TestDb;

const NOW: i64 = 1_800_000_000_000;
const HOUR: i64 = 3_600_000;
const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const CHARACTER: u64 = 2_112_625_428;
const PLANET: u64 = 40_000_001;
const ORE: u32 = 2268;
const HOME: u64 = 60_003_760;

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
                    product: Some(TypeId::new(ORE)),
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
                contents: Some(vec![(TypeId::new(ORE), 300)]),
            },
        ],
        routes: vec![Route {
            route_id: 10,
            source: 1,
            destination: 2,
            content_type: TypeId::new(ORE),
            quantity: 100,
        }],
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn forecasts_proposals_and_pickups_never_become_stock() {
    let t = TestDb::migrated().await;
    sqlx::query(
        "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
    )
    .bind(WS)
    .execute(t.db.pool())
    .await
    .unwrap();
    let w: WorkspaceId = WS.parse().unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let character = EveCharacterId::new(CHARACTER);

    let store = ColoniesStore::new(t.db.clone());
    store
        .commit_layouts(&w, character, &[layout()], UnixMillis(NOW), UnixMillis(NOW))
        .await
        .unwrap();
    let colonies = ColoniesService::new(
        store,
        Arc::new(SchematicBook::default()),
        clock.clone(),
        true,
        Duration::from_secs(6 * 3_600),
    );
    let inventory = inventory::ReservationService::new(
        inventory::InventoryStore::new(t.db.clone()),
        clock,
        true,
    );

    let group = GroupKey {
        source: StockSource::Character(character),
        location_id: HOME,
        type_id: TypeId::new(ORE),
    };
    let ask = |key: &str| ReserveRequest {
        idempotency_key: key.into(),
        owner_ref: "test".into(),
        group,
        quantity: 1,
    };

    // The colony forecasts 600 and stores 300, and inventory knows none of it.
    let overview = colonies.overview(&w).await.unwrap();
    assert_eq!(overview.colonies[0].expected[0].quantity.amount, Some(600));
    assert_eq!(
        inventory.reserve(&w, ask("forecast")).await,
        Err(ReservationError::Insufficient { available: 0 })
    );

    // A proposal and a confirmed pickup do not change that: stock appears only when inventory
    // observes it (an asset sync) or the pilot types it in.
    let proposal = colonies
        .propose_pickup(&w, character, PLANET, TypeId::new(ORE), 300)
        .await
        .unwrap();
    assert_eq!(
        inventory.reserve(&w, ask("proposal")).await,
        Err(ReservationError::Insufficient { available: 0 })
    );
    colonies
        .confirm_pickup(&w, &proposal.pickup_id, 300, "confirm-1")
        .await
        .unwrap();
    assert_eq!(
        inventory.reserve(&w, ask("collected")).await,
        Err(ReservationError::Insufficient { available: 0 })
    );
    assert_eq!(inventory.available(&w, group).await.unwrap().available, 0);
}
