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
