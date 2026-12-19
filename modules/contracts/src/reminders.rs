//! Private deadline reminders (ADR 0031). One reminder per obligation, deadline and threshold:
//! the tightest of 24 hours and 2 hours before the deadline. A reminder is sent only to the
//! workspace's own Discord user, after consent, and is never retried after a permanent failure.
//! Reminders only tell; nothing is transferred.

use std::sync::Arc;

use kernel::{
    Clock, DeliveryBlock, DeliveryFailure, DirectMessage, NotificationPermission,
    NotificationPolicy, NotificationSink, UnixMillis, WorkspaceDiscord,
};

use crate::{ContractsError, PendingReminder, SqliteContractsStore, Status};

/// Reminders handled per run.
const BATCH: u32 = 200;

/// What one run did.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct ReminderReport {
    pub sent: u32,
    /// Closed without a message: no Discord user, no consent, blocked, or no longer due.
    pub skipped: u32,
    /// Left pending for a later run after a transient failure.
    pub deferred: u32,
}

pub struct ReminderRunner {
    store: SqliteContractsStore,
    clock: Arc<dyn Clock>,
    sink: Arc<dyn NotificationSink>,
    policy: Arc<dyn NotificationPolicy>,
    discord: Arc<dyn WorkspaceDiscord>,
    enabled: bool,
}

fn port(e: &kernel::PortError) -> ContractsError {
    ContractsError::Storage(e.to_string())
}

fn message(reminder: &PendingReminder) -> DirectMessage {
    let when = reminder.deadline_at.as_i64().div_euclid(1_000);
    let lead = if reminder.threshold_secs <= 7_200 {
        "2 hours"
    } else {
        "24 hours"
    };
    DirectMessage {
        title: "Contract deadline".to_owned(),
        body: format!(
            "\"{}\" is due <t:{when}:R> (less than {lead} left). EVE Companion only reminds you: \
             nothing is transferred for you.",
            reminder.title
        ),
        // Discord accepts at most 25 characters. The first 24 hex digits retain 96 random bits.
        nonce: Some(format!("c{:.24}", reminder.id)),
        actions: Vec::new(),
    }
}

impl ReminderRunner {
    #[must_use]
    pub fn new(
        store: SqliteContractsStore,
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

    /// Queues what is due and sends it. With reminders switched off nothing is queued or sent.
    pub async fn run_once(&self) -> Result<ReminderReport, ContractsError> {
        let mut report = ReminderReport::default();
        if !self.enabled {
            return Ok(report);
        }
        let now = self.clock.now();
        self.store.enqueue_reminders(now).await?;
        let claimed = self.store.claim_reminders(BATCH, now).await?;
        for (at, reminder) in claimed.iter().enumerate() {
            let outcome = match self.handle(reminder, now).await {
                Ok(outcome) => outcome,
                Err(error) => {
                    // Free this claim and the unprocessed ones, not wait out their lease.
                    for unfinished in &claimed[at..] {
                        if let Err(release) = self.store.release_reminder(&unfinished.id).await {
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
                    // Give the reminder back so the next run, not the lease timeout, retries it.
                    self.store.release_reminder(&reminder.id).await?;
                    report.deferred += 1;
                    if stop {
                        for rest in &claimed[at + 1..] {
                            self.store.release_reminder(&rest.id).await?;
                        }
                        break;
                    }
                }
            }
        }
        Ok(report)
    }

    async fn handle(
        &self,
        reminder: &PendingReminder,
        now: UnixMillis,
    ) -> Result<Outcome, ContractsError> {
        let open = matches!(reminder.status, Status::Outstanding | Status::InProgress);
        let still_due = open
            && reminder.current_deadline_at == Some(reminder.deadline_at)
            && reminder.deadline_at > now
            && (reminder.threshold_secs == 7_200
                || reminder.deadline_at.as_i64().saturating_sub(now.as_i64()) > 7_200_000);
        if !still_due {
            return self.close(reminder, false, now).await;
        }
        let Some(user) = self
            .discord
            .discord_user(&reminder.workspace)
            .await
            .map_err(|e| port(&e))?
        else {
            return self.close(reminder, false, now).await;
        };
        let permission = self.policy.permission(user).await.map_err(|e| port(&e))?;
        if permission != NotificationPermission::Allowed {
            return self.close(reminder, false, now).await;
        }
        match self.sink.send_direct(user, &message(reminder)).await {
            Ok(()) => self.close(reminder, true, now).await,
            Err(DeliveryFailure::Blocked) => {
                self.policy
                    .block(user, DeliveryBlock::Blocked, now)
                    .await
                    .map_err(|e| port(&e))?;
                self.close(reminder, false, now).await
            }
            Err(DeliveryFailure::AppUninstalled) => {
                self.policy
                    .block(user, DeliveryBlock::Uninstalled, now)
                    .await
                    .map_err(|e| port(&e))?;
                self.close(reminder, false, now).await
            }
            Err(DeliveryFailure::Permanent(_)) => self.close(reminder, false, now).await,
            Err(DeliveryFailure::RateLimited { .. }) => Ok(Outcome::Deferred { stop: true }),
            Err(DeliveryFailure::Transient(_)) => Ok(Outcome::Deferred { stop: false }),
        }
    }

    async fn close(
        &self,
        reminder: &PendingReminder,
        sent: bool,
        now: UnixMillis,
    ) -> Result<Outcome, ContractsError> {
        self.store.resolve_reminder(&reminder.id, sent, now).await?;
        Ok(if sent {
            Outcome::Sent
        } else {
            Outcome::Skipped
        })
    }
}

enum Outcome {
    Sent,
    Skipped,
    Deferred { stop: bool },
}
