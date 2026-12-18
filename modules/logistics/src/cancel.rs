//! Cancellation: release what was not collected, keep what was.

use kernel::{Channel, EventKind, TripError, TripPhase, TripView, WorkspaceId};

use crate::releases;
use crate::rules;
use crate::service::{line_state, record, TripService};
use crate::store;

impl TripService {
    /// Cancels a trip. Reservations of lines not yet collected are released. Collected goods are
    /// never released: they stay in the pilot's custody until marked delivered, returned or lost.
    pub async fn cancel(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
    ) -> Result<TripView, TripError> {
        let _stock = self.lock_stock(w).await;
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        let lines = store::lines(&mut tx, w, trip).await?;
        let states: Vec<_> = lines.iter().map(line_state).collect();
        if rules::trip_phase(false, &states) == TripPhase::Reconciled {
            return Err(TripError::Blocked(
                "This trip is complete; there is nothing to cancel.",
            ));
        }
        for line in lines.iter().filter(|line| line.collected == 0) {
            let Some(id) = &line.reservation_id else {
                continue;
            };
            releases::queue(&mut tx, w, id).await?;
            store::clear_reservation(&mut tx, w, &line.id).await?;
            store::insert_event(
                &mut tx,
                w,
                trip,
                &line.id,
                EventKind::Released,
                line.type_id,
                line.quantity,
                line.quantity,
                Channel::Web,
                now,
            )
            .await?;
        }
        store::mark_cancelled(&mut tx, w, trip, now).await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        self.flush_releases(w).await;
        Ok(self.view(rec).await)
    }
}
