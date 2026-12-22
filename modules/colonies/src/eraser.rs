//! Deletion hooks (ADR 0025, ADR 0028): the workspace eraser and the character removal listener.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};
use platform_storage::{retry_transaction, StorageError};

use crate::ColoniesStore;

pub struct ColoniesEraser {
    store: ColoniesStore,
}

impl ColoniesEraser {
    #[must_use]
    pub fn new(store: ColoniesStore) -> Self {
        Self { store }
    }
}

fn port() -> PortError {
    PortError::new(ErrorCategory::TransientInfra, "colonies storage failure")
}

impl WorkspaceDataEraser for ColoniesEraser {
    fn module(&self) -> &'static str {
        "colonies"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            retry_transaction(self.store.db(), 4, || async {
                let mut tx = self.store.db().begin().await?;
                // Layouts cascade to pins, contents and routes.
                let mut removed = 0;
                removed += sqlx::query("DELETE FROM colonies_reminders WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed += sqlx::query("DELETE FROM colonies_pickups WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed += sqlx::query("DELETE FROM colonies_layouts WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed += sqlx::query("DELETE FROM colonies_observations WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                tx.commit().await.map_err(StorageError::from)?;
                Ok(removed)
            })
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "colonies erase failed");
                port()
            })
        })
    }
}

impl CharacterRemovalListener for ColoniesEraser {
    /// A removed character leaves nothing behind: layouts, reminders and the pickups recorded
    /// for it. (A revoked grant, by contrast, keeps confirmed pickups: see the sync source.)
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store.purge_character(w, c).await.map_err(|e| {
                tracing::warn!(error = %e, "colonies character removal failed");
                port()
            })?;
            let character = c.to_db().map_err(|_| port())?;
            sqlx::query(
                "DELETE FROM colonies_pickups WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(character)
            .execute(self.store.db().pool())
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "colonies character removal failed");
                port()
            })?;
            Ok(())
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::{at, character, layout, test_db, ws, HOUR, OTHER_WS, PLANET, WS};

    async fn count(t: &crate::testkit::TestDb, table: &str, workspace: &str) -> i64 {
        let sql = match table {
            "layouts" => "SELECT COUNT(*) FROM colonies_layouts WHERE workspace_id = $1",
            "pins" => "SELECT COUNT(*) FROM colonies_pins WHERE workspace_id = $1",
            "routes" => "SELECT COUNT(*) FROM colonies_routes WHERE workspace_id = $1",
            "reminders" => "SELECT COUNT(*) FROM colonies_reminders WHERE workspace_id = $1",
            "pickups" => "SELECT COUNT(*) FROM colonies_pickups WHERE workspace_id = $1",
            "observations" => "SELECT COUNT(*) FROM colonies_observations WHERE workspace_id = $1",
            other => panic!("{other}"),
        };
        sqlx::query_scalar(sql)
            .bind(workspace)
            .fetch_one(t.db.pool())
            .await
            .unwrap()
    }

    async fn seed(t: &crate::testkit::TestDb, workspace: &str, character_id: i64) {
        let store = ColoniesStore::new(t.db.clone());
        let mut l = layout(PLANET, Some(at(30 * HOUR)));
        l.character = EveCharacterId::new(u64::try_from(character_id).unwrap());
        store
            .commit_layouts(&ws(workspace), l.character, &[l.clone()], at(0), at(0))
            .await
            .unwrap();
        sqlx::query(
            "INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id,
                 type_id, proposed_amount, proposed_basis, state, proposed_at)
             VALUES ($1, $2, $3, $4, 2268, 5, 'assumed', 'proposed', 0)",
        )
        .bind(uuid::Uuid::new_v4().simple().to_string())
        .bind(workspace)
        .bind(character_id)
        .bind(i64::try_from(PLANET).unwrap())
        .execute(t.db.pool())
        .await
        .unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn workspace_erase_removes_every_row_of_that_workspace_only() {
        let t = test_db().await;
        seed(&t, WS, 1).await;
        seed(&t, OTHER_WS, 1).await;
        let eraser = ColoniesEraser::new(ColoniesStore::new(t.db.clone()));
        assert!(eraser.erase_workspace(&ws(WS)).await.unwrap() > 0);
        for table in [
            "layouts",
            "pins",
            "routes",
            "reminders",
            "pickups",
            "observations",
        ] {
            assert_eq!(count(&t, table, WS).await, 0, "{table}");
            assert!(count(&t, table, OTHER_WS).await > 0, "{table}");
        }
        // Idempotent.
        assert_eq!(eraser.erase_workspace(&ws(WS)).await.unwrap(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deleting_the_workspace_row_cascades_without_an_eraser() {
        let t = test_db().await;
        seed(&t, WS, 1).await;
        sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
            .bind(WS)
            .execute(t.db.pool())
            .await
            .unwrap();
        for table in [
            "layouts",
            "pins",
            "routes",
            "reminders",
            "pickups",
            "observations",
        ] {
            assert_eq!(count(&t, table, WS).await, 0, "{table}");
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn removing_a_character_removes_only_its_rows() {
        let t = test_db().await;
        seed(&t, WS, 1).await;
        seed(&t, WS, 2).await;
        let eraser = ColoniesEraser::new(ColoniesStore::new(t.db.clone()));
        eraser
            .character_removed(&ws(WS), EveCharacterId::new(1))
            .await
            .unwrap();
        let remaining: Vec<i64> =
            sqlx::query_scalar("SELECT character_id FROM colonies_pickups WHERE workspace_id = $1")
                .bind(WS)
                .fetch_all(t.db.pool())
                .await
                .unwrap();
        assert_eq!(remaining, vec![2]);
        assert_eq!(count(&t, "layouts", WS).await, 1);
        let _ = character();
    }
}
