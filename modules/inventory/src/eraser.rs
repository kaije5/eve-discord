//! Deletion hooks (ADR 0025, ADR 0028): the workspace eraser and the character removal listener.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};

use crate::{InventoryError, InventoryStore};

/// Erases a workspace's stock and follows a character that leaves it.
pub struct InventoryEraser {
    store: InventoryStore,
}

impl InventoryEraser {
    #[must_use]
    pub fn new(store: InventoryStore) -> Self {
        Self { store }
    }
}

fn port(error: &InventoryError) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, error.to_string())
}

impl WorkspaceDataEraser for InventoryEraser {
    fn module(&self) -> &'static str {
        "inventory"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move { self.store.erase_workspace(w).await.map_err(|e| port(&e)) })
    }
}

impl CharacterRemovalListener for InventoryEraser {
    /// Drops the character's snapshots and its reservations: the stock they held no longer
    /// belongs to the workspace. Manual stock, aliases and floors stay.
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store
                .purge_character_with_reservations(w, c)
                .await
                .map_err(|e| port(&e))
        })
    }
}

#[cfg(test)]
mod tests {
    use kernel::{
        CharacterRemovalListener, EveCharacterId, GroupKey, InventoryReservations, ManualClock,
        ReserveRequest, StockSource, TypeId, UnixMillis, WorkspaceDataEraser,
    };
    use std::sync::Arc;

    use super::*;
    use crate::testkit::{character, group, test_db, ws, CHARACTER, JITA, OTHER_WS, WS};
    use crate::{InventoryStore, ReservationService, SnapshotCommit};

    async fn count(db: &platform_storage::Database, table: &str, workspace: &str) -> i64 {
        let sql = match table {
            "snapshots" => "SELECT COUNT(*) FROM inventory_snapshots WHERE workspace_id = $1",
            "manual" => "SELECT COUNT(*) FROM inventory_manual_stock WHERE workspace_id = $1",
            "aliases" => "SELECT COUNT(*) FROM inventory_aliases WHERE workspace_id = $1",
            "floors" => "SELECT COUNT(*) FROM inventory_floors WHERE workspace_id = $1",
            "reservations" => "SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1",
            other => panic!("unknown table {other}"),
        };
        sqlx::query_scalar(sql)
            .bind(workspace)
            .fetch_one(db.pool())
            .await
            .unwrap()
    }

    /// Stock of every kind in `workspace` for the given characters.
    async fn fill(store: &InventoryStore, workspace: &str, characters: &[u64]) {
        for c in characters {
            store
                .commit_snapshot(&SnapshotCommit {
                    workspace: ws(workspace),
                    character: EveCharacterId::new(*c),
                    observed_at: None,
                    now: UnixMillis(1_000),
                    skipped_invalid: 0,
                    groups: vec![group(JITA, 34, 100)],
                })
                .await
                .unwrap();
        }
        store
            .add_manual(
                &ws(workspace),
                "web",
                JITA,
                TypeId::new(34),
                5,
                UnixMillis(1),
            )
            .await
            .unwrap();
        store
            .set_alias(&ws(workspace), JITA, "Home", UnixMillis(1))
            .await
            .unwrap();
        store
            .set_floor(&ws(workspace), TypeId::new(34), 3, UnixMillis(1))
            .await
            .unwrap();
    }

    fn reserve(c: u64) -> ReserveRequest {
        ReserveRequest {
            idempotency_key: format!("k{c}"),
            owner_ref: "trip".into(),
            group: GroupKey {
                source: StockSource::Character(EveCharacterId::new(c)),
                location_id: JITA,
                type_id: TypeId::new(34),
            },
            quantity: 10,
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn erase_workspace_removes_all_tables_and_is_idempotent() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        fill(&store, WS, &[CHARACTER]).await;
        fill(&store, OTHER_WS, &[CHARACTER]).await;
        let svc = ReservationService::new(
            store.clone(),
            Arc::new(ManualClock::new(UnixMillis(5_000))),
            true,
        );
        svc.reserve(&ws(WS), reserve(CHARACTER)).await.unwrap();
        let eraser = InventoryEraser::new(store.clone());
        assert_eq!(eraser.module(), "inventory");
        // One snapshot, manual entry, alias, floor and reservation (groups cascade with theirs).
        assert_eq!(eraser.erase_workspace(&ws(WS)).await.unwrap(), 5);
        for table in ["snapshots", "manual", "aliases", "floors", "reservations"] {
            assert_eq!(count(&t.db, table, WS).await, 0, "{table}");
        }
        // The other workspace is untouched, and a second run removes nothing.
        assert_eq!(count(&t.db, "snapshots", OTHER_WS).await, 1);
        assert_eq!(count(&t.db, "manual", OTHER_WS).await, 1);
        assert_eq!(eraser.erase_workspace(&ws(WS)).await.unwrap(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deleting_the_workspace_row_removes_every_inventory_row_and_late_snapshots_fail() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        fill(&store, WS, &[CHARACTER]).await;
        fill(&store, OTHER_WS, &[CHARACTER]).await;
        crate::testkit::delete_workspace_row(&t.db, WS).await;
        for table in ["snapshots", "manual", "aliases", "floors"] {
            assert_eq!(count(&t.db, table, WS).await, 0, "{table}");
            assert_eq!(count(&t.db, table, OTHER_WS).await, 1, "{table}");
        }
        let late = store
            .commit_snapshot(&SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: None,
                now: UnixMillis(9_000),
                skipped_invalid: 0,
                groups: vec![group(JITA, 34, 1)],
            })
            .await;
        assert!(late.is_err());
        assert_eq!(count(&t.db, "snapshots", WS).await, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn character_removed_purges_only_that_character() {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        fill(&store, WS, &[CHARACTER, 42]).await;
        let svc = ReservationService::new(
            store.clone(),
            Arc::new(ManualClock::new(UnixMillis(5_000))),
            true,
        );
        svc.reserve(&ws(WS), reserve(CHARACTER)).await.unwrap();
        svc.reserve(&ws(WS), reserve(42)).await.unwrap();
        let eraser = InventoryEraser::new(store.clone());
        eraser
            .character_removed(&ws(WS), character())
            .await
            .unwrap();
        assert!(store
            .current_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
        assert_eq!(
            store
                .current_groups(&ws(WS), EveCharacterId::new(42))
                .await
                .unwrap()
                .len(),
            1
        );
        assert_eq!(count(&t.db, "reservations", WS).await, 1);
        // Manual stock, aliases and floors belong to the workspace, not to a character.
        assert_eq!(count(&t.db, "manual", WS).await, 1);
        assert_eq!(count(&t.db, "aliases", WS).await, 1);
        eraser
            .character_removed(&ws(WS), character())
            .await
            .unwrap();
    }
}
