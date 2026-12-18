//! Read-only suggestions and the Discord entry point.

use kernel::{
    DiscordUserId, GroupKey, Leg, Suggestion, TripError, TripPhase, TripView, WorkspaceId,
};

use crate::rules;
use crate::service::{record, TripService};
use crate::store;

const MAX_SUGGESTIONS: usize = 50;
const MAX_OPEN_TRIPS: usize = 10;

impl TripService {
    /// Free stock the pilot could load, with how many units fit the trip's holds. The trip's
    /// origin is a label, not a place id, so every free group is listed; nothing is added.
    pub async fn suggestions(
        &self,
        w: &WorkspaceId,
        trip: &str,
    ) -> Result<Vec<Suggestion>, TripError> {
        let rec = {
            let mut tx = self
                .store
                .db()
                .pool()
                .begin()
                .await
                .map_err(store::storage)?;
            record(&mut tx, w, trip).await?
        };
        let overview = self
            .stock
            .overview(w)
            .await
            .map_err(|_| TripError::Unavailable)?;
        let mut out = Vec::new();
        for line in overview.lines.iter().filter(|l| l.available > 0) {
            let group = GroupKey {
                source: line.source,
                location_id: line.location_id,
                type_id: line.type_id,
            };
            let planned: u64 = rec
                .lines
                .iter()
                .filter(|l| {
                    l.source == Some(group) && l.reservation_id.is_none() && l.collected == 0
                })
                .map(|l| l.quantity)
                .sum();
            let free = line.available.saturating_sub(planned);
            if free == 0 {
                continue;
            }
            let unit = self
                .volumes
                .volume(line.type_id)
                .await
                .map_err(|_| TripError::Unavailable)?
                .map(|v| v.0)
                .filter(|v| *v > 0);
            let fits = unit.map(|unit| {
                let room: u64 = rec
                    .holds
                    .iter()
                    .filter(|h| rules::hold_accepts(h.accepted.as_deref(), line.type_id))
                    .map(|h| {
                        let used: u64 = rec
                            .lines
                            .iter()
                            .filter(|l| l.hold_id == h.id && l.leg == Leg::Outbound)
                            .map(|l| l.quantity.saturating_mul(l.unit_volume_micro_m3))
                            .fold(0, u64::saturating_add);
                        rules::fit(h.capacity_micro_m3, used, unit).unwrap_or(0)
                    })
                    .fold(0, u64::saturating_add);
                room.min(free)
            });
            out.push(Suggestion {
                group,
                type_name: line.type_name.clone(),
                location_label: line.location_label.clone(),
                available: free,
                fits,
            });
        }
        out.sort_by(|a, b| b.available.cmp(&a.available).then(a.group.cmp(&b.group)));
        out.truncate(MAX_SUGGESTIONS);
        Ok(out)
    }

    /// The Discord user's open trips: allocated and not finished, and not cancelled without goods
    /// in custody. A user with no workspace has none.
    pub async fn open_trips_for_discord(
        &self,
        user: DiscordUserId,
    ) -> Result<Vec<TripView>, TripError> {
        let Some(discord) = &self.discord else {
            return Ok(Vec::new());
        };
        let Some(w) = discord.workspace_of(user).await else {
            return Ok(Vec::new());
        };
        let mut open = Vec::new();
        for summary in self.list(&w).await? {
            let finished = summary.phase == TripPhase::Reconciled
                || (summary.phase == TripPhase::Cancelled && !summary.custody_open);
            if finished || summary.phase == TripPhase::Draft {
                continue;
            }
            open.push(self.get(&w, &summary.id).await?);
            if open.len() == MAX_OPEN_TRIPS {
                break;
            }
        }
        Ok(open)
    }
}
