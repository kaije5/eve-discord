//! Deletion hooks (ADR 0025, ADR 0028): the workspace eraser and the character removal listener.

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};

use crate::store::storage;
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
            async {
                let mut tx = self.store.db().begin().await.map_err(storage)?;
                let mut removed = 0;
                for sql in [
                    "DELETE FROM logistics_pending_releases WHERE workspace_id = ?",
                    "DELETE FROM logistics_events WHERE workspace_id = ?",
                    "DELETE FROM logistics_lines WHERE workspace_id = ?",
                    "DELETE FROM logistics_holds WHERE workspace_id = ?",
                    "DELETE FROM logistics_trips WHERE workspace_id = ?",
                ] {
                    removed += sqlx::query(sql)
                        .bind(w.as_str())
                        .execute(&mut *tx)
                        .await
                        .map_err(storage)?
                        .rows_affected();
                }
                tx.commit().await.map_err(storage)?;
                Ok(removed)
            }
            .await
            .map_err(port)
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
            async {
                let character = c.to_db().map_err(storage)?;
                let mut tx = self.store.db().begin().await.map_err(storage)?;
                let trips: Vec<String> = sqlx::query_scalar(
                    "SELECT DISTINCT trip_id FROM logistics_lines
                     WHERE workspace_id = ? AND source_character_id = ? AND collected = 0",
                )
                .bind(w.as_str())
                .bind(character)
                .fetch_all(&mut *tx)
                .await
                .map_err(storage)?;
                sqlx::query(
                    "DELETE FROM logistics_lines
                     WHERE workspace_id = ? AND source_character_id = ? AND collected = 0",
                )
                .bind(w.as_str())
                .bind(character)
                .execute(&mut *tx)
                .await
                .map_err(storage)?;
                for trip in trips {
                    sqlx::query(
                        "UPDATE logistics_trips SET version = version + 1
                         WHERE trip_id = ? AND workspace_id = ?",
                    )
                    .bind(&trip)
                    .bind(w.as_str())
                    .execute(&mut *tx)
                    .await
                    .map_err(storage)?;
                }
                tx.commit().await.map_err(storage)?;
                Ok::<(), kernel::TripError>(())
            }
            .await
            .map_err(port)
        })
    }
}
