//! Deletion hooks (ADR 0025, ADR 0028): the workspace eraser and the character removal listener.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};

use platform_storage::{retry_transaction, StorageError};

use crate::TripStore;

pub struct TripEraser {
    store: TripStore,
}

impl TripEraser {
    #[must_use]
    pub fn new(store: TripStore) -> Self {
        Self { store }
    }
}

fn port(_: kernel::TripError) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, "logistics storage failure")
}

impl WorkspaceDataEraser for TripEraser {
    fn module(&self) -> &'static str {
        "logistics"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            // Lock the trips first, in id order: every writer takes the trip lock before it
            // touches the trip's lines, so deleting children first would deadlock against it.
            // Nothing but the database is touched, so a deadlock victim runs it again.
            retry_transaction(self.store.db(), 4, || async {
                let mut tx = self.store.db().begin().await?;
                sqlx::query(
                    "SELECT trip_id FROM logistics_trips WHERE workspace_id = $1
                     ORDER BY trip_id FOR UPDATE",
                )
                .bind(w.as_str())
                .fetch_all(&mut *tx)
                .await?;
                let mut removed = 0;
                for sql in [
                    "DELETE FROM logistics_pending_releases WHERE workspace_id = $1",
                    "DELETE FROM logistics_events WHERE workspace_id = $1",
                    "DELETE FROM logistics_lines WHERE workspace_id = $1",
                    "DELETE FROM logistics_holds WHERE workspace_id = $1",
                    "DELETE FROM logistics_trips WHERE workspace_id = $1",
                ] {
                    removed += sqlx::query(sql)
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await?
                        .rows_affected();
                }
                tx.commit().await.map_err(StorageError::from)?;
                Ok(removed)
            })
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "logistics erase failed");
                port(kernel::TripError::Unavailable)
            })
        })
    }
}

impl CharacterRemovalListener for TripEraser {
    /// Drops the uncollected outbound lines that drew from the character: inventory removes the
    /// character's reservations itself, so those lines would point at stock that is gone. Lines
    /// already collected stay: the goods are with the pilot and need resolving.
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            let character = c
                .to_db()
                .map_err(|_| port(kernel::TripError::Unavailable))?;
            retry_transaction(self.store.db(), 4, || async {
                let mut tx = self.store.db().begin().await?;
                // Lock the affected trips in id order before touching their lines, the order
                // every other change to a trip uses.
                let trips: Vec<String> = sqlx::query_scalar(
                    "SELECT trip_id FROM logistics_trips
                     WHERE workspace_id = $1 AND trip_id IN (
                         SELECT trip_id FROM logistics_lines
                         WHERE workspace_id = $1 AND source_character_id = $2 AND collected = 0)
                     ORDER BY trip_id FOR UPDATE",
                )
                .bind(w.as_str())
                .bind(character)
                .fetch_all(&mut *tx)
                .await?;
                sqlx::query(
                    "DELETE FROM logistics_lines
                     WHERE workspace_id = $1 AND source_character_id = $2 AND collected = 0",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await?;
                for trip in &trips {
                    sqlx::query(
                        "UPDATE logistics_trips SET version = version + 1
                         WHERE trip_id = $1 AND workspace_id = $2",
                    )
                    .bind(trip)
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await?;
                }
                tx.commit().await.map_err(StorageError::from)?;
                Ok(())
            })
            .await
            .map_err(|e| {
                tracing::warn!(error = %e, "logistics character removal failed");
                port(kernel::TripError::Unavailable)
            })
        })
    }
}
