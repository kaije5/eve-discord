//! Confirmations: collection, delivery and the resolution of goods the pilot still holds.
//!
//! Every confirmation is absolute: "the total is now `target`, I saw `expected`". At `expected` the
//! line moves to `target`; already at `target` the call succeeds and changes nothing; anything else
//! is a conflict. A duplicate click, a second tab, the same button in Discord and a late retry
//! cannot count twice, and no idempotency key has to travel with them.

use kernel::{Channel, ReservationError, TripError, TripView, WorkspaceId};

use crate::service::{record, TripService};
use crate::store::{self, Counter};

impl TripService {
    async fn confirm(
        &self,
        w: &WorkspaceId,
        line_id: &str,
        counter: Counter,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> Result<TripView, TripError> {
        let _stock = self.lock_stock(w).await;
        // Read first: the reservation is consumed outside the transaction (another module's
        // database work must not run while this one holds the write lock).
        let (trip_id, preread) = {
            let mut conn = self
                .store
                .db()
                .pool()
                .acquire()
                .await
                .map_err(store::storage)?;
            let line = store::line_of_workspace(&mut conn, w, line_id).await?;
            (line.trip_id.clone(), line)
        };
        let outbound_pickup = counter == Counter::Collected && preread.source.is_some();
        // Set once this call consumed the line's reservation. The stock is gone then, so the
        // pickup must be recorded even if a cancellation committed in between.
        let mut consumed = false;
        if outbound_pickup && counter.of(&preread) == expected && target != counter.of(&preread) {
            // An outbound line is collected all at once: its reservation has no partial consume.
            if expected != 0 || target != preread.quantity {
                return Err(TripError::Invalid(
                    "An outbound line is collected all at once. Remove it and add the part you took.",
                ));
            }
            let Some(raw) = &preread.reservation_id else {
                return Err(TripError::Blocked("Allocate the trip first."));
            };
            let trip = {
                let mut conn = self
                    .store
                    .db()
                    .pool()
                    .acquire()
                    .await
                    .map_err(store::storage)?;
                store::trip_row(&mut conn, w, &trip_id).await?
            };
            if trip.cancelled_at.is_some() {
                return Err(TripError::Blocked("This trip is cancelled."));
            }
            self.require_fresh_exit(&trip)?;
            let id = raw.parse().map_err(|_| TripError::Unavailable)?;
            self.reservations
                .consume(w, &id)
                .await
                .map_err(|e| match e {
                    ReservationError::WrongState | ReservationError::NotFound => {
                        TripError::Blocked(
                            "The stock held for this line was released. Allocate the trip again.",
                        )
                    }
                    _ => TripError::Unavailable,
                })?;
            consumed = true;
        }

        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        // Trip first, then the line: the order every other change to a trip uses, so no two
        // transactions wait on each other. The lock also makes a second click on the same
        // button wait here and then see the first one's result.
        let trip = store::trip_row_locked(&mut tx, w, &trip_id).await?;
        let line = store::line_of_workspace(&mut tx, w, line_id).await?;
        let current = counter.of(&line);
        if current == target {
            // Already done, by this client or another: nothing to change.
            let rec = record(&mut tx, w, &trip_id).await?;
            return Ok(self.view(rec).await);
        }
        if expected != current || target < current {
            return Err(TripError::Conflict);
        }
        match counter {
            Counter::Collected => {
                if trip.cancelled_at.is_some() && !consumed {
                    return Err(TripError::Blocked("This trip is cancelled."));
                }
                if target > line.quantity {
                    return Err(TripError::Invalid("That is more than the line holds."));
                }
                if line.source.is_some() {
                    if expected != 0 || target != line.quantity {
                        return Err(TripError::Invalid(
                            "An outbound line is collected all at once. Remove it and add the part you took.",
                        ));
                    }
                    // A cancellation that raced the consume cleared the reservation id, but
                    // the stock was taken: the pickup stands.
                    if line.reservation_id.is_none() && !consumed {
                        return Err(TripError::Blocked("Allocate the trip first."));
                    }
                }
            }
            Counter::Delivered | Counter::Returned | Counter::Lost => {
                let others = line.delivered + line.returned + line.lost - current;
                if target + others > line.collected {
                    return Err(TripError::Invalid(
                        "You can only handle goods you have collected.",
                    ));
                }
            }
        }
        if !store::set_counter(&mut tx, w, line_id, counter, expected, target, now).await? {
            return Err(TripError::Conflict);
        }
        store::insert_event(
            &mut tx,
            w,
            &trip_id,
            line_id,
            counter.event(),
            line.type_id,
            target - current,
            target,
            channel,
            now,
        )
        .await?;
        store::touch(&mut tx, w, &trip_id, now).await?;
        let rec = record(&mut tx, w, &trip_id).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    /// "Collected is now `target`; I saw `expected`."
    pub async fn collect(
        &self,
        w: &WorkspaceId,
        line: &str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> Result<TripView, TripError> {
        self.confirm(w, line, Counter::Collected, expected, target, channel)
            .await
    }

    /// "Delivered is now `target`; I saw `expected`."
    pub async fn deliver(
        &self,
        w: &WorkspaceId,
        line: &str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> Result<TripView, TripError> {
        self.confirm(w, line, Counter::Delivered, expected, target, channel)
            .await
    }

    /// "Returned (or lost) is now `target`; I saw `expected`."
    pub async fn resolve(
        &self,
        w: &WorkspaceId,
        line: &str,
        expected: u64,
        target: u64,
        lost: bool,
        channel: Channel,
    ) -> Result<TripView, TripError> {
        let counter = if lost {
            Counter::Lost
        } else {
            Counter::Returned
        };
        self.confirm(w, line, counter, expected, target, channel)
            .await
    }
}
