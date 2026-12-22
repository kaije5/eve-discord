//! Extractor reminders (ADR 0035). One reminder per extractor, expiry and lead (24 h and 2 h). A
//! reminder goes only to the workspace's own Discord user, after consent, and is never retried
//! after a permanent failure. A restarted extractor has a new expiry, so its old reminders no
//! longer match the layout and are closed unsent. Reminders only tell; nothing is collected.
//!
//! Delivery is at least once: a crash between sending and recording leaves the claim to expire
//! and the reminder may be sent again. A recorded reminder is never sent again.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    Clock, ColonyError, DeliveryBlock, DeliveryFailure, DirectMessage, NotificationPermission,
    NotificationPolicy, NotificationSink, UnixMillis, WorkspaceDiscord, WorkspaceId,
};
use platform_storage::{retry_transaction, StorageError};

use crate::rules::{reminder_state, ReminderState};
use crate::store::{storage, uint};
use crate::ColoniesStore;

/// Reminders handled per run.
const BATCH: i64 = 200;
/// How long a claim holds a reminder before another run may take it.
const LEASE: Duration = Duration::from_secs(300);

/// What one run did.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct ReminderReport {
    pub sent: u32,
    /// Closed without a message: lapsed, no Discord user, no consent, or blocked.
    pub skipped: u32,
    /// Left pending for a later run after a transient failure.
    pub deferred: u32,
}

#[derive(Debug, Clone)]
struct Pending {
    id: String,
    workspace: WorkspaceId,
    expiry: UnixMillis,
    lead: Duration,
    planet_type: String,
}

pub struct ReminderRunner {
    store: ColoniesStore,
    clock: Arc<dyn Clock>,
    sink: Arc<dyn NotificationSink>,
    policy: Arc<dyn NotificationPolicy>,
    discord: Arc<dyn WorkspaceDiscord>,
    enabled: bool,
}

fn port(e: &kernel::PortError) -> ColonyError {
    tracing::warn!(error = %e, "colonies reminder port failure");
    ColonyError::Unavailable
}

fn message(p: &Pending) -> DirectMessage {
    let when = p.expiry.as_i64().div_euclid(1_000);
    let lead = if p.lead <= Duration::from_secs(7_200) {
        "2 hours"
    } else {
        "24 hours"
    };
    DirectMessage {
        title: "Extractor ending".to_owned(),
        body: format!(
            "An extractor on your {} colony ends <t:{when}:R> (less than {lead} left). EVE \
             Companion only reminds you: restart it and collect in game.",
            p.planet_type
        ),
        // Discord accepts at most 25 characters. The first 24 hex digits retain 96 random bits.
        nonce: Some(format!("p{:.24}", p.id)),
        actions: Vec::new(),
    }
}

impl ReminderRunner {
    #[must_use]
    pub fn new(
        store: ColoniesStore,
        clock: Arc<dyn Clock>,
        sink: Arc<dyn NotificationSink>,
        policy: Arc<dyn NotificationPolicy>,
        discord: Arc<dyn WorkspaceDiscord>,
        enabled: bool,
    ) -> Self {
        Self {
            store,
            clock,
            sink,
            policy,
            discord,
            enabled,
        }
    }

    /// Sends what is due. With reminders switched off nothing is claimed, sent or changed.
    pub async fn run_once(&self) -> Result<ReminderReport, ColonyError> {
        let mut report = ReminderReport::default();
        if !self.enabled {
            return Ok(report);
        }
        let now = self.clock.now();
        let claimed = self.claim(now).await?;
        for (at, reminder) in claimed.iter().enumerate() {
            let outcome = match self.handle(reminder).await {
                Ok(outcome) => outcome,
                Err(error) => {
                    // Free this claim and the unprocessed ones, not wait out their lease.
                    for unfinished in &claimed[at..] {
                        if let Err(release) = self.release(&unfinished.id).await {
                            tracing::warn!(%release, "could not release a reminder claim");
                        }
                    }
                    return Err(error);
                }
            };
            match outcome {
                Outcome::Sent => report.sent += 1,
                Outcome::Skipped => report.skipped += 1,
                Outcome::Deferred { stop } => {
                    self.release(&reminder.id).await?;
                    report.deferred += 1;
                    if stop {
                        for rest in &claimed[at + 1..] {
                            self.release(&rest.id).await?;
                        }
                        break;
                    }
                }
            }
        }
        Ok(report)
    }

    async fn handle(&self, p: &Pending) -> Result<Outcome, ColonyError> {
        // The clock is read again for every reminder: an earlier send in the batch may have taken
        // a while.
        let now = self.clock.now();
        if reminder_state(p.lead, p.expiry, now) != ReminderState::Due {
            return self.close(p, false, now).await;
        }
        let Some(user) = self
            .discord
            .discord_user(&p.workspace)
            .await
            .map_err(|e| port(&e))?
        else {
            return self.close(p, false, now).await;
        };
        let permission = self.policy.permission(user).await.map_err(|e| port(&e))?;
        if permission != NotificationPermission::Allowed {
            return self.close(p, false, now).await;
        }
        // A sync may have restarted the extractor and closed this reminder while the lookups above
        // ran. Send only if it is still pending and still matches the stored extractor.
        if !self.still_current(p).await? {
            return Ok(Outcome::Skipped);
        }
        match self.sink.send_direct(user, &message(p)).await {
            Ok(()) => self.close(p, true, now).await,
            Err(DeliveryFailure::Blocked) => {
                self.policy
                    .block(user, DeliveryBlock::Blocked, now)
                    .await
                    .map_err(|e| port(&e))?;
                self.close(p, false, now).await
            }
            Err(DeliveryFailure::AppUninstalled) => {
                self.policy
                    .block(user, DeliveryBlock::Uninstalled, now)
                    .await
                    .map_err(|e| port(&e))?;
                self.close(p, false, now).await
            }
            Err(DeliveryFailure::Permanent(_)) => self.close(p, false, now).await,
            Err(DeliveryFailure::RateLimited { .. }) => Ok(Outcome::Deferred { stop: true }),
            Err(DeliveryFailure::Transient(_)) => Ok(Outcome::Deferred { stop: false }),
        }
    }

    async fn still_current(&self, p: &Pending) -> Result<bool, ColonyError> {
        let found: Option<i64> = sqlx::query_scalar(
            "SELECT 1::BIGINT FROM colonies_reminders r
             WHERE r.reminder_id = $1 AND r.state = 'pending'
               AND EXISTS (
                   SELECT 1 FROM colonies_pins x
                   WHERE x.workspace_id = r.workspace_id AND x.character_id = r.character_id
                     AND x.planet_id = r.planet_id AND x.pin_id = r.pin_id
                     AND x.expiry_at = r.expiry_at)",
        )
        .bind(&p.id)
        .fetch_optional(self.store.db().pool())
        .await
        .map_err(storage)?;
        Ok(found.is_some())
    }

    async fn close(
        &self,
        p: &Pending,
        sent: bool,
        now: UnixMillis,
    ) -> Result<Outcome, ColonyError> {
        sqlx::query(
            "UPDATE colonies_reminders
             SET state = CASE WHEN $2 THEN 'sent' ELSE 'closed' END, closed_at = $3,
                 claimed_until = NULL
             WHERE reminder_id = $1 AND state = 'pending'",
        )
        .bind(&p.id)
        .bind(sent)
        .bind(now.as_i64())
        .execute(self.store.db().pool())
        .await
        .map_err(storage)?;
        Ok(if sent {
            Outcome::Sent
        } else {
            Outcome::Skipped
        })
    }

    async fn release(&self, id: &str) -> Result<(), ColonyError> {
        sqlx::query(
            "UPDATE colonies_reminders SET claimed_until = NULL
             WHERE reminder_id = $1 AND state = 'pending'",
        )
        .bind(id)
        .execute(self.store.db().pool())
        .await
        .map_err(storage)?;
        Ok(())
    }

    /// Takes the reminders whose lead window has begun, for one lease. Only a reminder that still
    /// matches an extractor of the current layout is taken.
    async fn claim(&self, now: UnixMillis) -> Result<Vec<Pending>, ColonyError> {
        let until = now
            .as_i64()
            .saturating_add(i64::try_from(LEASE.as_millis()).map_err(storage)?);
        let db = self.store.db();
        let rows: Vec<(String, String, i64, i64, String)> = retry_transaction(db, 4, || async {
            let mut tx = db.begin().await?;
            let rows = sqlx::query_as(
                "WITH due AS (
                     SELECT r.reminder_id FROM colonies_reminders r
                     WHERE r.state = 'pending'
                       AND (r.claimed_until IS NULL OR r.claimed_until <= $1)
                       AND r.expiry_at - r.lead_secs * 1000 <= $1
                       AND EXISTS (
                           SELECT 1 FROM colonies_pins p
                           WHERE p.workspace_id = r.workspace_id AND p.character_id = r.character_id
                             AND p.planet_id = r.planet_id AND p.pin_id = r.pin_id
                             AND p.expiry_at = r.expiry_at)
                     ORDER BY r.expiry_at LIMIT $3 FOR UPDATE SKIP LOCKED)
                 UPDATE colonies_reminders r SET claimed_until = $2
                 FROM due, colonies_layouts l
                 WHERE r.reminder_id = due.reminder_id
                   AND l.workspace_id = r.workspace_id AND l.character_id = r.character_id
                   AND l.planet_id = r.planet_id
                 RETURNING r.reminder_id, r.workspace_id, r.expiry_at, r.lead_secs, l.planet_type",
            )
            .bind(now.as_i64())
            .bind(until)
            .bind(BATCH)
            .fetch_all(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(rows)
        })
        .await
        .map_err(storage)?;
        rows.into_iter()
            .map(|(id, workspace, expiry, lead, planet_type)| {
                Ok(Pending {
                    id,
                    workspace: workspace.parse().map_err(storage)?,
                    expiry: UnixMillis(expiry),
                    lead: Duration::from_secs(uint(lead)?),
                    planet_type,
                })
            })
            .collect()
    }
}

enum Outcome {
    Sent,
    Skipped,
    Deferred { stop: bool },
}
