//! A migrated temporary PostgreSQL database and sample layouts for the colonies tests.
#![allow(dead_code)]

use kernel::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};
use platform_storage::Database;

use crate::model::{Extractor, Layout, Pin, Role, Route};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const PLANET: u64 = 40_000_001;
pub const NOW: UnixMillis = UnixMillis(1_800_000_000_000);
pub const HOUR: i64 = 3_600_000;
pub const ORE: u32 = 2268;

pub use platform_storage::testing::TestDb;

/// A migrated disposable PostgreSQL database with both workspaces seeded. Needs
/// `TEST_POSTGRES_URL`; tests that call it carry `#[ignore]`.
pub async fn test_db() -> TestDb {
    let t = TestDb::migrated().await;
    for workspace in [WS, OTHER_WS] {
        seed_workspace(&t.db, workspace).await;
    }
    t
}

pub async fn seed_workspace(db: &Database, workspace: &str) {
    sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)")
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

pub fn at(offset_ms: i64) -> UnixMillis {
    UnixMillis(NOW.as_i64() + offset_ms)
}

/// One colony: an extractor (pin 1) expiring at `expiry`, routed to a storage pin (2) whose
/// contents are observed, and a factory (3) with no recipe set.
pub fn layout(planet: u64, expiry: Option<UnixMillis>) -> Layout {
    Layout {
        character: character(),
        planet_id: planet,
        planet_type: "barren".into(),
        solar_system_id: 30_000_001,
        upgrade_level: 4,
        last_update: at(-HOUR),
        pins: vec![
            Pin {
                pin_id: 1,
                type_id: TypeId::new(2848),
                role: Role::Extractor(Extractor {
                    product: Some(TypeId::new(ORE)),
                    cycle_secs: 1800,
                    qty_per_cycle: 100,
                    heads: 4,
                    install: Some(at(-HOUR)),
                    expiry,
                }),
                contents: None,
            },
            Pin {
                pin_id: 2,
                type_id: TypeId::new(2473),
                role: Role::Other,
                contents: Some(vec![(TypeId::new(ORE), 300)]),
            },
            Pin {
                pin_id: 3,
                type_id: TypeId::new(2470),
                role: Role::Factory { schematic_id: None },
                contents: Some(vec![]),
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
