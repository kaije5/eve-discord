#![allow(clippy::unwrap_used, clippy::expect_used)]
//! The dashboard asks for the alert count of a workspace; market alerts stay keyed by Discord
//! user (ADR 0028, 2026-12-18 update). The composition root maps one to the other.

use std::time::Duration;

use accounts::{AccountStore, SqliteAccountStore};
use companion::wiring::WorkspaceAlertCount;
use kernel::{ActiveAlertCount, DiscordUserId, UnixMillis, WorkspaceId};
use market_alerts::AlertCounter;
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

async fn database() -> (TempDir, Database) {
    let dir = tempfile::tempdir().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("test.db"),
        max_connections: 2,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    (dir, db)
}

async fn alert(db: &Database, id: i64, owner: i64, status: &str) {
    sqlx::query(
        "INSERT INTO market_alerts_alerts (alert_id, demand_key, owner_id, region_id, type_id, \
         scope, side, kind, direction, price_threshold, repeat, cooldown_ms, status, created_at, \
         updated_at) VALUES (?, 'k' || ?, ?, 10000002, 34, 'region', 'sell', 'price', 'above', \
         100, 1, 0, ?, 0, 0)",
    )
    .bind(id)
    .bind(id)
    .bind(owner)
    .bind(status)
    .execute(db.pool())
    .await
    .unwrap();
}

fn counter(db: &Database) -> WorkspaceAlertCount {
    WorkspaceAlertCount::new(
        std::sync::Arc::new(SqliteAccountStore::new(db.clone())),
        AlertCounter(db.clone()),
    )
}

#[tokio::test]
async fn counts_the_active_alerts_of_the_discord_user_attached_to_the_workspace() {
    let (_dir, db) = database().await;
    let store = SqliteAccountStore::new(db.clone());
    let mine = store
        .ensure_discord_workspace(DiscordUserId::new(1), UnixMillis(1))
        .await
        .unwrap();
    let other = store
        .ensure_discord_workspace(DiscordUserId::new(2), UnixMillis(1))
        .await
        .unwrap();
    alert(&db, 1, 1, "active").await;
    alert(&db, 2, 1, "active").await;
    alert(&db, 3, 1, "paused").await;
    alert(&db, 4, 2, "active").await;

    let count = counter(&db);
    assert_eq!(count.active_alerts(&mine).await.unwrap(), 2);
    assert_eq!(count.active_alerts(&other).await.unwrap(), 1);
}

#[tokio::test]
async fn a_workspace_without_discord_or_an_unknown_one_has_no_alerts() {
    let (_dir, db) = database().await;
    alert(&db, 1, 1, "active").await;
    let unknown: WorkspaceId = "0123456789abcdef0123456789abcdef".parse().unwrap();
    assert_eq!(counter(&db).active_alerts(&unknown).await.unwrap(), 0);
}
