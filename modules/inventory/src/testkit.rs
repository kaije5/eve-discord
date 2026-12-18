//! A migrated temporary SQLite database and sample data for the inventory tests.
#![allow(dead_code)]

use std::time::Duration;

use kernel::{EveCharacterId, TypeId, WorkspaceId};
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

use crate::{RootKind, StockGroup};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const JITA: u64 = 60_003_760;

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
    TestDb { db, _dir: dir }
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
