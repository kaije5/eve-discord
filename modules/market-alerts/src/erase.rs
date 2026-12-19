//! Account deletion for this module (ADR 0025): every alert, crossing and notification record of
//! one user, and the alerts' market-demand holds.
//!
//! Step 1 marks the alerts `deleted` and raises their version, so an evaluation already in flight
//! loses its guarded write and new evaluations skip them. Step 2 releases the holds; a failure
//! leaves the rows, so a retry finds the holders again. Step 3 deletes the rows. Every step can be
//! repeated.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{Clock, DiscordUserId, MarketDemand, PortError, UnixMillis, UserDataEraser};
use platform_storage::{Database, StorageError};

use crate::model::holder_key;
use crate::AlertError;

pub struct AlertEraser {
    db: Database,
    demand: Arc<dyn MarketDemand>,
    clock: Arc<dyn Clock>,
}

impl AlertEraser {
    #[must_use]
    pub fn new(db: Database, demand: Arc<dyn MarketDemand>, clock: Arc<dyn Clock>) -> Self {
        Self { db, demand, clock }
    }

    async fn erase(&self, owner: DiscordUserId) -> Result<u64, AlertError> {
        let keys = mark_owner_deleted(&self.db, owner, self.clock.now()).await?;
        for key in keys {
            self.demand.release(holder_key(&key)).await?;
        }
        delete_owner(&self.db, owner).await
    }
}

fn owner_db(owner: DiscordUserId) -> Result<i64, AlertError> {
    owner
        .to_db()
        .map_err(|_| AlertError::Validation("Discord user id out of range".into()))
}

/// Marks every alert of `owner` deleted and returns the demand keys of all of them, including
/// alerts deleted earlier (releasing is idempotent).
pub(crate) async fn mark_owner_deleted(
    db: &Database,
    owner: DiscordUserId,
    now: UnixMillis,
) -> Result<Vec<String>, AlertError> {
    let owner = owner_db(owner)?;
    let mut tx = db.begin().await?;
    sqlx::query(
        "UPDATE market_alerts_alerts SET status = 'deleted', version = version + 1, updated_at = $1
         WHERE owner_id = $2 AND status <> 'deleted'",
    )
    .bind(now.as_i64())
    .bind(owner)
    .execute(&mut *tx)
    .await?;
    let keys = sqlx::query_scalar(
        "SELECT demand_key FROM market_alerts_alerts WHERE owner_id = $1 ORDER BY alert_id",
    )
    .bind(owner)
    .fetch_all(&mut *tx)
    .await?;
    tx.commit().await.map_err(StorageError::from)?;
    Ok(keys)
}

/// Deletes the notification records, crossings and alerts of `owner`; returns the row count.
/// Crossings are reached through the owner's alert ids (`ix_market_alerts_alerts_owner`, then
/// `ix_market_alerts_events_alert`), because `owner_id` on crossings has no index.
async fn delete_owner(db: &Database, owner: DiscordUserId) -> Result<u64, AlertError> {
    let owner = owner_db(owner)?;
    let mut tx = db.begin().await?;
    // Lock the owner's alerts, in id order, before any dependent row is deleted.
    sqlx::query("SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1 ORDER BY alert_id FOR UPDATE")
        .bind(owner)
        .fetch_all(&mut *tx)
        .await?;
    let mut removed = 0;
    for sql in [
        "DELETE FROM market_alerts_notifications WHERE event_id IN
           (SELECT event_id FROM market_alerts_events WHERE alert_id IN
              (SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1))",
        "DELETE FROM market_alerts_events WHERE alert_id IN
           (SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1)",
        "DELETE FROM market_alerts_alerts WHERE owner_id = $1",
    ] {
        removed += sqlx::query(sql)
            .bind(owner)
            .execute(&mut *tx)
            .await?
            .rows_affected();
    }
    tx.commit().await.map_err(StorageError::from)?;
    Ok(removed)
}

impl UserDataEraser for AlertEraser {
    fn module(&self) -> &'static str {
        "market-alerts"
    }

    fn erase_user(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u64, PortError>> {
        Box::pin(async move {
            self.erase(user)
                .await
                .map_err(|e| PortError::new(e.category(), e.to_string()))
        })
    }
}
