//! Deletion hooks (ADR 0025, ADR 0028): the workspace eraser and the character removal listener.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};
use platform_storage::{retry_transaction, StorageError};

use crate::IndustryStore;

pub struct IndustryEraser {
    store: IndustryStore,
}

impl IndustryEraser {
    #[must_use]
    pub fn new(store: IndustryStore) -> Self {
        Self { store }
    }
}

fn port() -> PortError {
    PortError::new(ErrorCategory::TransientInfra, "industry storage failure")
}

impl WorkspaceDataEraser for IndustryEraser {
    fn module(&self) -> &'static str {
        "industry"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            retry_transaction(self.store.db(), 4, || async {
                let mut tx = self.store.db().begin().await?;
                // Children first; the workspace row's cascade would also remove them.
                let mut removed = 0;
                removed += sqlx::query("DELETE FROM industry_plan_inputs WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed += sqlx::query("DELETE FROM industry_plans WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_recipe_materials WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                removed += sqlx::query("DELETE FROM industry_blueprints WHERE workspace_id = $1")
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
                removed += sqlx::query(
                    "DELETE FROM industry_character_blueprints WHERE workspace_id = $1",
                )
                .bind(w.as_str())
                .execute(&mut *tx)
                .await?
                .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_character_jobs WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_character_skills WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_character_standings WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_observation_state WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                removed +=
                    sqlx::query("DELETE FROM industry_facility_profiles WHERE workspace_id = $1")
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                tx.commit().await.map_err(StorageError::from)?;
                Ok(removed)
            })
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "industry erase failed");
                port()
            })
        })
    }
}

impl CharacterRemovalListener for IndustryEraser {
    /// Inventory deletes the character's reservations, so a plan that still only holds them has
    /// nothing behind it: it is cancelled and its inputs count as settled. An installed job is a
    /// fact in the game and stays. Blueprints keep their entry but lose the owner link.
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            let character = c.to_db().map_err(|_| port())?;
            retry_transaction(self.store.db(), 4, || async {
                let mut tx = self.store.db().begin().await?;
                sqlx::query(
                    "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1
                     FOR NO KEY UPDATE",
                )
                .bind(w.as_str())
                .fetch_optional(&mut *tx)
                .await?;
                sqlx::query(
                    "UPDATE industry_plan_inputs SET settled = 1
                     WHERE workspace_id = $1 AND plan_id IN (
                         SELECT plan_id FROM industry_plans
                         WHERE workspace_id = $1 AND source_character_id = $2
                           AND state IN ('pending', 'reserved'))",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await?;
                sqlx::query(
                    "UPDATE industry_plans SET state = 'cancelled', version = version + 1
                     WHERE workspace_id = $1 AND source_character_id = $2
                       AND state IN ('pending', 'reserved')",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await?;
                sqlx::query(
                    "UPDATE industry_blueprints SET owner_character_id = NULL
                     WHERE workspace_id = $1 AND owner_character_id = $2",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await?;
                // The observation an adopted blueprint came from goes with the character.
                sqlx::query(
                    "UPDATE industry_blueprints SET source_character_id = NULL, source_item_id = NULL
                     WHERE workspace_id = $1 AND source_character_id = $2",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await?;
                    sqlx::query(
                        "DELETE FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2",
                    )
                        .bind(w.as_str())
                        .bind(character)
                        .execute(&mut *tx)
                        .await?;
                    sqlx::query(
                        "DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2",
                    )
                        .bind(w.as_str())
                        .bind(character)
                        .execute(&mut *tx)
                        .await?;
                    sqlx::query(
                        "DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2",
                    )
                        .bind(w.as_str())
                        .bind(character)
                        .execute(&mut *tx)
                        .await?;
                    sqlx::query(
                        "DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2",
                    )
                        .bind(w.as_str())
                        .bind(character)
                        .execute(&mut *tx)
                        .await?;
                    sqlx::query(
                        "DELETE FROM industry_observation_state WHERE workspace_id = $1 AND character_id = $2",
                    )
                        .bind(w.as_str())
                        .bind(character)
                        .execute(&mut *tx)
                        .await?;
                tx.commit().await.map_err(StorageError::from)?;
                Ok(())
            })
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "industry character removal failed");
                port()
            })
        })
    }
}
