//! Durable notification delivery. Redis carries identifiers only.
use crate::{store::notifications, AlertError, AlertEvent, StoredAlert};
use kernel::{
    CatalogLookup, DeliveryBlock, DeliveryFailure, DirectMessage, DiscordUserId, Job, JobContext,
    NotificationPermission, NotificationPolicy, NotificationSink, Queue, Scope, UnixMillis,
};
use platform_storage::Database;
use serde::{Deserialize, Serialize};
use std::sync::atomic::{AtomicU64, Ordering};
use std::{sync::Arc, time::Duration};

#[derive(Debug, Serialize, Deserialize)]
pub struct SendNotification {
    pub event_id: i64,
    pub attempt: u32,
}

impl Job for SendNotification {
    const JOB_TYPE: &'static str = "SendNotification";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Notifications;
}

pub(crate) const WORKER_TIMEOUT_MS: i64 = 45_000;
const MAX_SENDS: u32 = 4;
const SAVE_ATTEMPTS: usize = 3;
const SEND_TIMEOUT: Duration = Duration::from_secs(20);

#[derive(Debug, Default, Clone, Copy)]
pub struct NotificationMetrics {
    pub sent: u64,
    pub failed: u64,
    pub retried: u64,
}

pub struct NotificationWorker {
    pub(crate) send_timeout: Duration,
    sent: AtomicU64,
    failed: AtomicU64,
    retried: AtomicU64,
    db: Database,
    catalog: Arc<dyn CatalogLookup>,
    policy: Arc<dyn NotificationPolicy>,
    sink: Arc<dyn NotificationSink>,
}

fn block_reason(code: &str) -> Option<DeliveryBlock> {
    match code {
        "50278" => Some(DeliveryBlock::Uninstalled),
        "50007" => Some(DeliveryBlock::Blocked),
        "permission_denied" | "invalid_destination" => Some(DeliveryBlock::Other),
        _ => None,
    }
}

impl NotificationWorker {
    pub fn new(
        db: Database,
        catalog: Arc<dyn CatalogLookup>,
        policy: Arc<dyn NotificationPolicy>,
        sink: Arc<dyn NotificationSink>,
    ) -> Self {
        Self {
            send_timeout: SEND_TIMEOUT,
            sent: AtomicU64::default(),
            failed: AtomicU64::default(),
            retried: AtomicU64::default(),
            db,
            catalog,
            policy,
            sink,
        }
    }

    #[must_use]
    pub fn metrics(&self) -> NotificationMetrics {
        NotificationMetrics {
            sent: self.sent.load(Ordering::Relaxed),
            failed: self.failed.load(Ordering::Relaxed),
            retried: self.retried.load(Ordering::Relaxed),
        }
    }

    async fn message(
        &self,
        id: i64,
        alert: &StoredAlert,
        event: &AlertEvent,
    ) -> Result<DirectMessage, AlertError> {
        let spec = &alert.spec;
        let item = self
            .catalog
            .item_name(spec.market.type_id)
            .await?
            .unwrap_or_else(|| format!("item {}", spec.market.type_id.get()));
        let region = self
            .catalog
            .region_name(spec.market.region)
            .await?
            .unwrap_or_else(|| format!("region {}", spec.market.region.get()));
        let station = match spec.scope {
            Scope::Location(id) => self.catalog.station(id).await?.map(|s| s.name),
            _ => None,
        };
        let mut message = crate::notification(event, spec, &item, &region, station.as_deref());
        message.nonce = Some(format!("eve:{id}"));
        message.actions = crate::discord::actions(id, spec.repeat);
        Ok(message)
    }

    /// Finalize a recipient failure separately so replay only repairs account state.
    async fn block(
        &self,
        id: i64,
        user: DiscordUserId,
        reason: DeliveryBlock,
        at: UnixMillis,
    ) -> Result<(), AlertError> {
        self.policy.block(user, reason, at).await?;
        notifications::finish_block(&self.db, id).await?;
        Ok(())
    }

    pub async fn run(&self, ctx: &JobContext, job: SendNotification) -> Result<(), AlertError> {
        let id = job.event_id;
        if id <= 0 || !(1..=MAX_SENDS).contains(&job.attempt) {
            return Err(AlertError::Validation("Invalid notification job.".into()));
        }
        let now = ctx.clock.now();
        let Some((row, alert)) = notifications::load(&self.db, &job, now).await? else {
            return Ok(());
        };
        let event = row.event(&alert)?;
        if row.state == "blocking" {
            let reason = row
                .last_error
                .as_deref()
                .and_then(block_reason)
                .ok_or_else(|| AlertError::Storage("missing recipient failure".into()))?;
            return self
                .block(id, alert.owner, reason, UnixMillis(row.updated_at))
                .await;
        }
        let message = self.message(id, &alert, &event).await?;
        if ctx.cancel.is_cancelled() {
            return Err(AlertError::Contended);
        }
        let state = match self.policy.permission(alert.owner).await? {
            NotificationPermission::Allowed => "sending",
            NotificationPermission::Blocked => "suppressed_blocked",
            NotificationPermission::NoConsent => "suppressed_no_consent",
        };
        // Claim and count exactly one network attempt. A concurrent pause or delete wins if
        // committed before this statement. Never hold the write lock over HTTP.
        let started = ctx.clock.now();
        let claimed = notifications::claim(&self.db, &job, started, state).await?;
        if !claimed || state != "sending" {
            return Ok(());
        }
        let result = tokio::time::timeout(
            self.send_timeout,
            self.sink.send_direct(alert.owner, &message),
        )
        .await;
        self.finish(ctx, job, alert.owner, started, result).await
    }

    async fn finish(
        &self,
        ctx: &JobContext,
        job: SendNotification,
        user: DiscordUserId,
        started: UnixMillis,
        result: Result<Result<(), DeliveryFailure>, tokio::time::error::Elapsed>,
    ) -> Result<(), AlertError> {
        let now = ctx.clock.now();
        let (code, retry) = match result {
            Err(_) => (Some("timeout"), Some(Duration::ZERO)),
            Ok(result) => match result {
                Ok(()) => (None, None),
                Err(DeliveryFailure::Blocked) => (Some("50007"), None),
                Err(DeliveryFailure::AppUninstalled) => (Some("50278"), None),
                Err(DeliveryFailure::Permanent(reason)) => (
                    Some(match reason.as_str() {
                        "permission_denied" => "permission_denied",
                        "invalid_destination" => "invalid_destination",
                        "authentication" => "authentication",
                        _ => "unknown",
                    }),
                    None,
                ),
                Err(DeliveryFailure::Transient(_)) => (Some("temporary"), Some(Duration::ZERO)),
                Err(DeliveryFailure::RateLimited { retry_after }) => {
                    (Some("rate_limited"), Some(retry_after.unwrap_or_default()))
                }
            },
        };
        let block = code.and_then(block_reason);
        let due = retry
            .filter(|_| job.attempt < MAX_SENDS)
            .map(|hint| now.plus(hint.max(Duration::from_secs(1 << job.attempt))));
        let state = if block.is_some() {
            "blocking"
        } else if due.is_some() {
            "pending"
        } else if code.is_some() {
            "failed"
        } else {
            "sent"
        };
        // The result is known and the message must not be sent again, so retry the save here.
        // The row stays `sending` until it succeeds, and a replay skips that state.
        // Stamp the row, and any block, with the request start. Explicit tests use their start
        // time too, so an older delayed rejection cannot overwrite a newer successful test.
        let outcome = retry_save(|| {
            notifications::finish(
                &self.db,
                &job,
                ctx.correlation_id,
                (started, now),
                state,
                code,
                due,
            )
        })
        .await?;
        let Some(outcome) = outcome else {
            tracing::info!(correlation_id=%ctx.correlation_id,attempt=job.attempt,"market notification sent; its owner was erased meanwhile");
            return Ok(());
        };
        match outcome.as_str() {
            "sent" => &self.sent,
            "pending" => &self.retried,
            _ => &self.failed,
        }
        .fetch_add(1, Ordering::Relaxed);
        tracing::info!(correlation_id=%ctx.correlation_id,attempt=job.attempt,%outcome,code,"market notification attempt");
        if let Some(reason) = block {
            self.block(job.event_id, user, reason, started).await?;
        }
        Ok(())
    }
}

/// Run `save` up to `SAVE_ATTEMPTS` times and return the first success or the last error.
/// Attempts run back to back: a failed save is a database error, not a rate limit.
pub(crate) async fn retry_save<T, F, Fut>(mut save: F) -> Result<T, AlertError>
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = Result<T, AlertError>>,
{
    let mut last = None;
    for _ in 0..SAVE_ATTEMPTS {
        match save().await {
            Ok(value) => return Ok(value),
            Err(error) => last = Some(error),
        }
    }
    Err(last.unwrap_or_else(|| AlertError::Storage("no save attempt".into())))
}
