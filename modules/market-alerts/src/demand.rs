//! Keeps each alert's market-demand hold in step with its status (ADR 0021).
//!
//! The alert row and the hold live in different transactions (the hold belongs to market data).
//! Holds are idempotent and keyed per alert, so the sync reads the committed status, applies it,
//! and reads again: if the status changed meanwhile, it applies the new one. Whoever finishes last
//! has acted on a status read after its own action, so concurrent pause and resume converge. A
//! crash between the alert commit and the hold is repaired by [`DemandSync::reconcile`] at start.

use std::sync::Arc;

use kernel::MarketDemand;
use platform_storage::Database;

use crate::model::{holder_key, AlertId, Status, HOLDER_PREFIX};
use crate::{store, AlertError};

/// Enough for any realistic burst of concurrent changes to one alert.
const MAX_ROUNDS: usize = 5;

pub struct DemandSync {
    db: Database,
    demand: Arc<dyn MarketDemand>,
}

impl DemandSync {
    #[must_use]
    pub fn new(db: Database, demand: Arc<dyn MarketDemand>) -> Self {
        Self { db, demand }
    }

    pub(crate) fn port(&self) -> &dyn MarketDemand {
        self.demand.as_ref()
    }

    /// Holds the alert's market while it is active and releases it otherwise.
    pub async fn sync(&self, id: AlertId) -> Result<(), AlertError> {
        let mut applied: Option<bool> = None;
        for _ in 0..MAX_ROUNDS {
            let mut conn = self.db.pool().acquire().await?;
            let Some(alert) = store::get(&mut conn, id).await? else {
                return Ok(());
            };
            drop(conn);
            let wanted = alert.status == Status::Active;
            if applied == Some(wanted) {
                return Ok(());
            }
            if wanted {
                self.demand.hold(alert.holder(), alert.spec.market).await?;
            } else {
                self.demand.release(alert.holder()).await?;
            }
            applied = Some(wanted);
        }
        Err(AlertError::Contended)
    }

    /// Makes this module's holds exactly the active alerts. Run at every start. Returns the alerts
    /// whose market is no longer valid (their holds were skipped).
    pub async fn reconcile(&self) -> Result<Vec<AlertId>, AlertError> {
        let mut conn = self.db.pool().acquire().await?;
        let active = store::all_active(&mut conn).await?;
        drop(conn);
        let holds = active.iter().map(|a| (a.holder(), a.spec.market)).collect();
        let skipped = self
            .demand
            .replace_holds(HOLDER_PREFIX.to_owned(), holds)
            .await?;
        Ok(active
            .iter()
            .filter(|a| skipped.contains(&holder_key(&a.demand_key)))
            .map(|a| a.id)
            .collect())
    }
}
