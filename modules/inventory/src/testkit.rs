//! A migrated temporary PostgreSQL database and sample data for the inventory tests.
#![allow(dead_code)]

use kernel::{EveCharacterId, TypeId, WorkspaceId};
use platform_storage::Database;

use crate::{RootKind, StockGroup};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const JITA: u64 = 60_003_760;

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

/// The platform's workspace row that every inventory row refers to.
pub async fn seed_workspace(db: &Database, workspace: &str) {
    sqlx::query("INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)")
        .bind(workspace)
        .execute(db.pool())
        .await
        .unwrap();
}

/// Removes the workspace row the way account deletion does; inventory rows follow by cascade.
pub async fn delete_workspace_row(db: &Database, workspace: &str) {
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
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

pub fn group(location: u64, type_id: u32, eligible: u64) -> StockGroup {
    StockGroup {
        root_location_id: location,
        root_kind: RootKind::Station,
        type_id: TypeId::new(type_id),
        eligible,
        assembled: 0,
        fitted: 0,
        hold: 0,
        non_transferable: 0,
        unresolved: 0,
    }
}
