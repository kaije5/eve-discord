//! Release intents are committed with the trip change, then retried idempotently.

use kernel::{ReservationError, TripError, WorkspaceId};
use sqlx::SqliteConnection;

use crate::{service::TripService, store::storage};

pub(crate) async fn queue(
    conn: &mut SqliteConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<(), TripError> {
    sqlx::query(
        "INSERT INTO logistics_pending_releases (workspace_id, reservation_id)
         VALUES (?, ?) ON CONFLICT DO NOTHING",
    )
    .bind(w.as_str())
    .bind(id)
    .execute(conn)
    .await
    .map_err(storage)?;
    Ok(())
}

impl TripService {
    /// Retries releases that survived a restart.
    pub async fn recover_pending_releases(&self) -> Result<(), TripError> {
        let workspaces: Vec<String> =
            sqlx::query_scalar("SELECT DISTINCT workspace_id FROM logistics_pending_releases")
                .fetch_all(self.store.db().pool())
                .await
                .map_err(storage)?;
        for raw in workspaces {
            let workspace = raw.parse().map_err(storage)?;
            let _stock = self.lock_stock(&workspace).await;
            self.flush_releases(&workspace).await;
        }
        Ok(())
    }

    pub(crate) async fn flush_releases(&self, w: &WorkspaceId) {
        if self.finish_releases(w).await.is_err() {
            tracing::warn!("logistics stock release is pending; will retry");
        }
    }

    async fn finish_releases(&self, w: &WorkspaceId) -> Result<(), TripError> {
        let pool = self.store.db().pool();
        let pending: Vec<String> = sqlx::query_scalar(
            "SELECT reservation_id FROM logistics_pending_releases WHERE workspace_id = ?",
        )
        .bind(w.as_str())
        .fetch_all(pool)
        .await
        .map_err(storage)?;
        for raw in pending {
            let id = raw.parse().map_err(storage)?;
            match self.reservations.release(w, &id).await {
                Ok(()) | Err(ReservationError::NotFound) => {}
                Err(ReservationError::WrongState) => {
                    // Inventory already consumed the stock; a release can never undo that.
                    tracing::warn!("logistics release found already consumed stock");
                }
                Err(_) => {
                    tracing::warn!("logistics stock release is pending; will retry");
                    continue;
                }
            }
            sqlx::query(
                "DELETE FROM logistics_pending_releases WHERE workspace_id = ? AND reservation_id = ?",
            )
            .bind(w.as_str())
            .bind(&raw)
            .execute(pool)
            .await
            .map_err(storage)?;
        }
        Ok(())
    }
}
