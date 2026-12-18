//! Manifest and shopping lines: what a hold accepts, what fits, and whether the stock is there.

use kernel::{Leg, NewLine, ReservationError, TripError, TripView, WorkspaceId};

use crate::rules;
use crate::service::{clean, new_id, record, TripService};
use crate::store::{self, NewLineRow};

const MAX_LINES: usize = 200;
/// Largest quantity of one line: far above any hold, far below `i64::MAX`.
pub(crate) const MAX_QUANTITY: u64 = 1_000_000_000_000;

impl TripService {
    /// Adds one line. Outbound lines name the stock group they draw from; the stock check here
    /// is a hint, the atomic one is the reservation made by `allocate`.
    pub async fn add_line(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        line: NewLine,
    ) -> Result<TripView, TripError> {
        self.require_dispatch()?;
        if !(1..=MAX_QUANTITY).contains(&line.quantity)
            || line.value_limit_hundredths.is_some_and(|v| v < 0)
        {
            return Err(TripError::Invalid("Enter a quantity of at least 1."));
        }
        let requirement = if line.requirement_ref.trim().is_empty() {
            "manual".to_owned()
        } else {
            clean(&line.requirement_ref)?
        };
        match (line.leg, line.source) {
            (Leg::Outbound, Some(group)) if group.type_id == line.type_id => {}
            (Leg::Outbound, _) => {
                return Err(TripError::Invalid(
                    "Choose the stock this load comes from, for the same item.",
                ))
            }
            (Leg::Return, None) => {}
            (Leg::Return, Some(_)) => {
                return Err(TripError::Invalid(
                    "A shopping line is bought at the destination, not taken from stock.",
                ))
            }
        }
        let unit = self
            .volumes
            .volume(line.type_id)
            .await
            .map_err(|_| TripError::Unavailable)?
            .map(|v| v.0)
            .filter(|v| *v > 0)
            .ok_or(TripError::Blocked(
                "The volume of this item is unknown, so it cannot be loaded.",
            ))?;
        let available = match line.source {
            Some(group) => Some(
                self.reservations
                    .available(w, group)
                    .await
                    .map_err(|e| match e {
                        ReservationError::NotFound | ReservationError::Invalid => {
                            TripError::NotFound
                        }
                        _ => TripError::Unavailable,
                    })?
                    .available,
            ),
            None => None,
        };

        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        let holds = store::holds(&mut tx, w, trip).await?;
        let lines = store::lines(&mut tx, w, trip).await?;
        let hold = holds
            .iter()
            .find(|h| h.id == line.hold_id)
            .ok_or(TripError::NotFound)?;
        if lines.len() >= MAX_LINES {
            return Err(TripError::Blocked("Too many lines on this trip."));
        }
        if !rules::hold_accepts(hold.accepted.as_deref(), line.type_id) {
            return Err(TripError::Blocked("That hold does not accept this item."));
        }
        let used: u64 = lines
            .iter()
            .filter(|l| l.hold_id == hold.id && l.leg == line.leg)
            .map(|l| l.quantity.saturating_mul(l.unit_volume_micro_m3))
            .fold(0, u64::saturating_add);
        let fits = rules::fit(hold.capacity_micro_m3, used, unit).unwrap_or(0);
        if line.quantity > fits {
            return Err(TripError::DoesNotFit { fits });
        }
        if let (Some(group), Some(available)) = (line.source, available) {
            let planned: u64 = lines
                .iter()
                .filter(|l| l.source == Some(group))
                .map(|l| l.quantity)
                .sum();
            let free = available.saturating_sub(planned);
            if line.quantity > free {
                return Err(TripError::Insufficient { available: free });
            }
        }
        store::insert_line(
            &mut tx,
            w,
            &NewLineRow {
                id: &new_id(),
                trip_id: trip,
                leg: line.leg,
                hold_id: &line.hold_id,
                type_id: line.type_id,
                quantity: line.quantity,
                unit_volume_micro_m3: unit,
                source: line.source,
                requirement_ref: &requirement,
                value_limit_hundredths: line.value_limit_hundredths,
            },
            now,
        )
        .await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    /// Removes a line that has not been collected. An allocated line gives its stock back first.
    pub async fn remove_line(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        line: &str,
    ) -> Result<TripView, TripError> {
        // Look first, so a stale or foreign request never releases anything.
        let (current, reservation) = {
            let mut conn = self
                .store
                .db()
                .pool()
                .acquire()
                .await
                .map_err(store::storage)?;
            let t = store::trip_row(&mut conn, w, trip).await?;
            if t.version != version {
                return Err(TripError::Conflict);
            }
            let l = store::line_row(&mut conn, w, trip, line).await?;
            (l.collected, l.reservation_id)
        };
        if current > 0 {
            return Err(TripError::Blocked(
                "Collected goods stay in custody. Mark them delivered, returned or lost.",
            ));
        }
        if let Some(raw) = reservation {
            let id = raw.parse().map_err(|_| TripError::Unavailable)?;
            self.reservations
                .release(w, &id)
                .await
                .map_err(|e| match e {
                    ReservationError::WrongState => {
                        TripError::Blocked("This stock was already used. Reload the trip.")
                    }
                    _ => TripError::Unavailable,
                })?;
        }
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        let row = store::line_row(&mut tx, w, trip, line).await?;
        if row.collected > 0 {
            return Err(TripError::Conflict);
        }
        if row.reservation_id.is_some() {
            store::insert_event(
                &mut tx,
                w,
                trip,
                line,
                kernel::EventKind::Released,
                row.type_id,
                row.quantity,
                row.quantity,
                kernel::Channel::Web,
                now,
            )
            .await?;
        }
        store::delete_line(&mut tx, w, line).await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }
}
