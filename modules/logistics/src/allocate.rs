//! Allocation: reserving the stock of every outbound line through the inventory port.
//!
//! The reservation and the row it belongs to live in different modules and cannot share a
//! transaction. Each line's reservation has a persisted idempotency key
//! (`logistics:{trip}:{line}:{revision}`), so after a crash between the two the next call finds
//! the same reservation and saves it. If the key's reservation was released, the revision moves on
//! and a fresh reservation is made.

use kernel::{
    Channel, EventKind, ReservationError, ReservationId, ReservationState, ReserveRequest,
    TripError, TripView, WorkspaceId,
};

use crate::service::{record, TripService};
use crate::store::{self, LineRow, TripRow};
use crate::{releases, rules};

/// Tries after a key turned out to hold a released reservation.
const MAX_REVISIONS: u64 = 3;

fn reservation_failure(error: ReservationError) -> TripError {
    match error {
        ReservationError::Insufficient { available } => TripError::Insufficient { available },
        ReservationError::Disabled => TripError::Blocked("New reservations are switched off."),
        ReservationError::Invalid => TripError::Invalid("This load cannot be reserved."),
        _ => TripError::Unavailable,
    }
}

impl TripService {
    /// A wormhole route needs an exit reported within the limit; a gate route does not.
    pub(crate) fn require_fresh_exit(&self, trip: &TripRow) -> Result<(), TripError> {
        if !rules::needs_fresh_exit(trip.outbound, trip.inbound) {
            return Ok(());
        }
        match &trip.exit {
            None => Err(TripError::Blocked(
                "Report the exit before dispatch: this route crosses a wormhole.",
            )),
            Some((_, _, at)) => {
                match rules::exit_state(*at, self.clock.now(), self.settings.exit_stale_after) {
                    kernel::ExitState::Fresh => Ok(()),
                    kernel::ExitState::Stale => Err(TripError::Blocked(
                        "The exit report is stale. Confirm the exit again before dispatch.",
                    )),
                }
            }
        }
    }

    async fn reserve_line(
        &self,
        w: &WorkspaceId,
        trip: &str,
        line: &LineRow,
    ) -> Result<(ReservationId, u64), TripError> {
        let Some(group) = line.source else {
            return Err(TripError::Unavailable);
        };
        let mut revision = line.revision;
        loop {
            let made = self
                .reservations
                .reserve(
                    w,
                    ReserveRequest {
                        idempotency_key: format!("logistics:{trip}:{}:{revision}", line.id),
                        owner_ref: format!("trip:{trip}:line:{}", line.id),
                        group,
                        quantity: line.quantity,
                    },
                )
                .await
                .map_err(reservation_failure)?;
            if made.state == ReservationState::Active {
                return Ok((made.id, revision));
            }
            revision = revision.checked_add(1).ok_or(TripError::Unavailable)?;
            let mut conn = self
                .store
                .db()
                .pool()
                .acquire()
                .await
                .map_err(store::storage)?;
            store::advance_revision(&mut conn, w, &line.id, revision).await?;
            if revision - line.revision > MAX_REVISIONS {
                return Err(TripError::Unavailable);
            }
        }
    }

    /// Reserves every outbound line that has no reservation. All or nothing: if one line cannot
    /// be reserved, the others made in this call are given back and nothing is saved.
    pub async fn allocate(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
    ) -> Result<TripView, TripError> {
        self.require_dispatch()?;
        let _stock = self.lock_stock(w).await;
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
            return Err(TripError::Blocked("This trip is cancelled."));
        }
        if lines.is_empty() {
            return Err(TripError::Invalid("Add at least one line first."));
        }
        self.require_fresh_exit(&row)?;

        self.flush_releases(w).await;
        let mut made: Vec<(LineRow, ReservationId, u64)> = Vec::new();
        for line in lines
            .iter()
            .filter(|l| l.source.is_some() && l.reservation_id.is_none() && l.collected == 0)
        {
            match self.reserve_line(w, trip, line).await {
                Ok((id, revision)) => made.push((line.clone(), id, revision)),
                Err(error) => {
                    self.give_back(w, &made).await?;
                    return Err(error);
                }
            }
        }

        let now = self.clock.now();
        let saved = async {
            let mut tx = self.store.db().begin().await.map_err(store::storage)?;
            store::bump(&mut tx, w, trip, version, now).await?;
            for (line, id, revision) in &made {
                if !store::set_reservation(&mut tx, w, &line.id, id.as_str(), *revision, now)
                    .await?
                {
                    return Err(TripError::Conflict);
                }
                store::insert_event(
                    &mut tx,
                    w,
                    trip,
                    &line.id,
                    EventKind::Allocated,
                    line.type_id,
                    line.quantity,
                    line.quantity,
                    Channel::Web,
                    now,
                )
                .await?;
            }
            let rec = record(&mut tx, w, trip).await?;
            tx.commit().await.map_err(store::storage)?;
            Ok::<_, TripError>(rec)
        }
        .await;
        match saved {
            Ok(rec) => Ok(self.view(rec).await),
            Err(error) => {
                self.give_back(w, &made).await?;
                Err(error)
            }
        }
    }

    /// Retire the keys and durably queue their release before returning the original error.
    async fn give_back(
        &self,
        w: &WorkspaceId,
        made: &[(LineRow, ReservationId, u64)],
    ) -> Result<(), TripError> {
        if made.is_empty() {
            return Ok(());
        }
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        for (line, id, revision) in made {
            let saved: bool = sqlx::query_scalar(
                "SELECT EXISTS (SELECT 1 FROM logistics_lines
                  WHERE workspace_id = $1 AND line_id = $2 AND reservation_id = $3)",
            )
            .bind(w.as_str())
            .bind(&line.id)
            .bind(id.as_str())
            .fetch_one(&mut *tx)
            .await
            .map_err(store::storage)?;
            if !saved {
                let next = revision.checked_add(1).ok_or(TripError::Unavailable)?;
                store::advance_revision(&mut tx, w, &line.id, next).await?;
                releases::queue(&mut tx, w, id.as_str()).await?;
            }
        }
        tx.commit().await.map_err(store::storage)?;
        self.flush_releases(w).await;
        Ok(())
    }
}
