//! A migrated PostgreSQL test database and sample data for the finance tests.
#![allow(dead_code)]

use kernel::{EveCharacterId, UnixMillis, WorkspaceId};
use platform_storage::Database;

use crate::{
    Category, JournalKind, NewLot, NewSale, WalletCommit, WalletJournal, WalletTransaction,
};

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
pub const OTHER_WS: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
pub const CHARACTER: u64 = 2_112_625_428;
pub const OTHER_CHARACTER: u64 = 2_112_625_999;
pub const JITA: u64 = 60_003_760;
pub const DAY: i64 = 86_400_000;
pub const NOW: i64 = 1_000 * DAY;
pub const TRIT: u32 = 34;

pub use platform_storage::testing::TestDb;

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

/// A manual purchase of 100 Tritanium at 5.00 ISK, no fees.
pub fn lot(at: i64) -> NewLot {
    NewLot {
        workspace: ws(WS),
        character: None,
        type_id: TRIT,
        quantity: 100,
        unit_cost: Some(500),
        fees: 0,
        location_id: Some(JITA),
        acquired_at: UnixMillis(at),
        category: Category::Unclassified,
        note: String::new(),
        author: "pilot".into(),
        now: UnixMillis(NOW),
    }
}

/// A manual sale of 40 Tritanium at 8.00 ISK, fees not entered.
pub fn sale(at: i64) -> NewSale {
    NewSale {
        workspace: ws(WS),
        character: None,
        type_id: TRIT,
        quantity: 40,
        unit_price: 800,
        fees: None,
        location_id: Some(JITA),
        sold_at: UnixMillis(at),
        category: Category::Unclassified,
        note: String::new(),
        author: "pilot".into(),
        now: UnixMillis(NOW),
    }
}

pub fn transaction(id: u64, journal: u64, is_buy: bool, at: i64) -> WalletTransaction {
    WalletTransaction {
        transaction_id: id,
        journal_ref_id: journal,
        type_id: TRIT,
        quantity: 40,
        unit_price: 800,
        is_buy,
        location_id: JITA,
        date: UnixMillis(at),
    }
}

pub fn journal(id: u64, kind: JournalKind, amount: i64, context: Option<u64>) -> WalletJournal {
    WalletJournal {
        journal_id: id,
        kind,
        amount,
        context_id: context,
        context_id_type: context.map(|_| "market_transaction_id".to_owned()),
        date: UnixMillis(NOW - DAY),
    }
}

pub fn commit(
    now: i64,
    transactions: Vec<WalletTransaction>,
    journal: Vec<WalletJournal>,
) -> WalletCommit {
    WalletCommit {
        workspace: ws(WS),
        character: character(),
        now: UnixMillis(now),
        observed_at: Some(UnixMillis(now - 5_000)),
        skipped_invalid: 0,
        skipped_other: 0,
        transactions,
        journal,
    }
}
