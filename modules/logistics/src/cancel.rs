//! Cancellation: release what was not collected, keep what was.

use kernel::{Channel, EventKind, ReservationError, TripError, TripPhase, TripView, WorkspaceId};

use crate::service::{record, TripService};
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
        let (row, lines) = {
            let mut conn = self
                .store
                .db()
                .pool()
                .acquire()
                .await
                .map_err(store::storage)?;
            let row = store::trip_row(&mut conn, w, trip).await?;
            (row, store::lines(&mut conn, w, trip).await?)
        };
        if row.version != version {
            return Err(TripError::Conflict);
        }
        if row.cancelled_at.is_some() {
            return Err(TripError::Blocked("This trip is already cancelled."));
        }
        let current = self.get(w, trip).await?;
        if current.phase == TripPhase::Reconciled {
            return Err(TripError::Blocked(
                "This trip is complete; there is nothing to cancel.",
            ));
        }
        let held: Vec<_> = lines
            .iter()
            .filter(|l| l.collected == 0 && l.reservation_id.is_some())
            .collect();
        for line in &held {
            let Some(raw) = &line.reservation_id else {
                continue;
            };
            let id = raw.parse().map_err(|_| TripError::Unavailable)?;
            self.reservations
                .release(w, &id)
                .await
                .map_err(|e| match e {
                    ReservationError::WrongState => {
                        TripError::Blocked("Some stock was already used. Reload the trip.")
                    }
                    _ => TripError::Unavailable,
                })?;
        }
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        for line in &held {
            // `bump` ran first, so a collection that raced with this cancel is seen here.
            let fresh = store::line_row(&mut tx, w, trip, &line.id).await?;
            if fresh.collected > 0 {
                return Err(TripError::Conflict);
            }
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
        Ok(self.view(rec).await)
    }
}
