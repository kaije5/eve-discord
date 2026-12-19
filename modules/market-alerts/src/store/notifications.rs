//! PostgreSQL persistence for private market delivery and its outbox.
use crate::{store, AlertError, AlertEvent, AlertId, Delivery, SendNotification, StoredAlert};
use kernel::{DiscordUserId, Isk, Job, JobEnvelope, UnixMillis};
use platform_storage::{outbox, Connection, Database, StorageError};
use uuid::Uuid;

impl SendNotification {
    async fn enqueue(
        &self,
        conn: &mut Connection,
        correlation: Uuid,
        now: UnixMillis,
        due: UnixMillis,
    ) -> Result<(), AlertError> {
        let key = format!("market-dm:{}:{}", self.event_id, self.attempt);
        let env = JobEnvelope::new(self, key, correlation, now, due)
            .map_err(|e| AlertError::Storage(e.to_string()))?;
        outbox::enqueue_at(conn, Self::JOB_TYPE, Self::QUEUE, &env, now, due).await?;
        Ok(())
    }
}

pub(crate) async fn queue(
    conn: &mut Connection,
    event_id: i64,
    correlation: Uuid,
    now: UnixMillis,
) -> Result<(), AlertError> {
    sqlx::query(
        "INSERT INTO market_alerts_notifications(event_id,state,updated_at) VALUES ($1,'pending',$2)",
    )
    .bind(event_id)
    .bind(now.0)
    .execute(&mut *conn)
    .await?;
    SendNotification {
        event_id,
        attempt: 1,
    }
    .enqueue(conn, correlation, now, now)
    .await
}

/// Like [`queue`], but a crossing that already has a notification row is left alone, so two
/// backfills that read the same events cannot fail each other or send twice.
async fn queue_if_absent(
    conn: &mut Connection,
    event_id: i64,
    correlation: Uuid,
    now: UnixMillis,
) -> Result<(), AlertError> {
    let inserted = sqlx::query(
        "INSERT INTO market_alerts_notifications(event_id,state,updated_at) VALUES ($1,'pending',$2)
         ON CONFLICT (event_id) DO NOTHING",
    )
    .bind(event_id)
    .bind(now.0)
    .execute(&mut *conn)
    .await?
    .rows_affected();
    if inserted == 0 {
        return Ok(());
    }
    SendNotification {
        event_id,
        attempt: 1,
    }
    .enqueue(conn, correlation, now, now)
    .await
}

/// Import eligible Phase 5 events in bounded transactions. Never backfill suppressed crossings.
pub async fn backfill(db: &Database, now: UnixMillis) -> Result<(), AlertError> {
    sqlx::query(
        "UPDATE market_alerts_notifications SET state='failed',last_error='unconfirmed'
        WHERE state='sending' AND updated_at<=$1",
    )
    .bind(now.0.saturating_sub(crate::delivery::WORKER_TIMEOUT_MS))
    .execute(db.pool())
    .await?;
    loop {
        let mut tx = db.begin().await?;
        let ids: Vec<(i64, String)> = sqlx::query_as(
            "SELECT e.event_id,a.status FROM market_alerts_events e
            JOIN market_alerts_alerts a USING(alert_id)
            LEFT JOIN market_alerts_notifications n USING(event_id)
            WHERE e.delivery='pending' AND e.outcome='triggered' AND n.event_id IS NULL ORDER BY e.event_id LIMIT 100",
        )
        .fetch_all(&mut *tx)
        .await?;
        for (id, status) in &ids {
            if matches!(status.as_str(), "paused" | "deleted") {
                sqlx::query(
                    "INSERT INTO market_alerts_notifications (event_id, state, updated_at)
                     VALUES ($1, 'cancelled', $2) ON CONFLICT (event_id) DO NOTHING",
                )
                .bind(id)
                .bind(now.0)
                .execute(&mut *tx)
                .await?;
            } else {
                queue_if_absent(&mut tx, *id, Uuid::new_v4(), now).await?;
            }
        }
        tx.commit().await.map_err(StorageError::from)?;
        if ids.len() < 100 {
            return Ok(());
        }
    }
}

#[derive(sqlx::FromRow)]
pub(crate) struct Crossing {
    alert_id: i64,
    owner_id: i64,
    price: i64,
    baseline: Option<i64>,
    deviation: Option<String>,
    observed_at: i64,
    created_at: i64,
    pub(crate) state: String,
    pub(crate) last_error: Option<String>,
    pub(crate) updated_at: i64,
}

impl Crossing {
    pub(crate) fn event(&self, alert: &StoredAlert) -> Result<AlertEvent, AlertError> {
        if alert.owner.to_db().ok() != Some(self.owner_id) || self.owner_id <= 0 {
            return Err(AlertError::NotFound);
        }
        Ok(AlertEvent {
            alert: alert.id,
            owner: alert.owner,
            triggered: true,
            price: Isk::from_hundredths(self.price),
            baseline: self.baseline.map(Isk::from_hundredths),
            deviation: self
                .deviation
                .as_deref()
                .map(str::parse)
                .transpose()
                .map_err(|_| AlertError::Storage("invalid recorded deviation".into()))?,
            observed_at: UnixMillis(self.observed_at),
            delivery: Delivery::Pending,
            created_at: UnixMillis(self.created_at),
        })
    }
}

pub(crate) async fn finish_block(db: &Database, id: i64) -> Result<(), AlertError> {
    sqlx::query(
        "UPDATE market_alerts_notifications SET state='failed'
         WHERE event_id=$1 AND state='blocking'",
    )
    .bind(id)
    .execute(db.pool())
    .await?;

    Ok(())
}

pub(crate) async fn load(
    db: &Database,
    job: &SendNotification,
    now: UnixMillis,
) -> Result<Option<(Crossing, StoredAlert)>, AlertError> {
    let id = job.event_id;
    let mut conn = db.pool().acquire().await?;
    let row: Option<Crossing> = sqlx::query_as(
        "SELECT e.alert_id,e.owner_id,e.price,e.baseline,e.deviation,e.observed_at,e.created_at,
            n.state,n.last_error,n.updated_at FROM market_alerts_notifications n JOIN market_alerts_events e USING(event_id)
            WHERE n.event_id=$1 AND e.delivery='pending' AND e.outcome='triggered'
            AND (n.state='blocking' OR (n.state='pending' AND n.attempts+1=$2 AND COALESCE(n.next_attempt_at,0)<=$3))",
    )
    .bind(id)
    .bind(i64::from(job.attempt))
    .bind(now.0)
    .fetch_optional(&mut *conn)
    .await?;
    let Some(row) = row else {
        // A process can die between dispatch and storing the reply. Never guess that
        // Discord refused or accepted the message, or send an unconfirmed DM again.
        sqlx::query(
            "UPDATE market_alerts_notifications SET state='failed',last_error='unconfirmed'
                WHERE event_id=$1 AND state='sending' AND updated_at<=$2",
        )
        .bind(id)
        .bind(now.0.saturating_sub(crate::delivery::WORKER_TIMEOUT_MS))
        .execute(&mut *conn)
        .await?;
        return Ok(None);
    };
    // `None`: the owner's account was deleted after the row was read (ADR 0025).
    let Some(alert) = store::get(&mut conn, AlertId(row.alert_id)).await? else {
        return Ok(None);
    };
    drop(conn);

    Ok(Some((row, alert)))
}

pub(crate) async fn claim(
    db: &Database,
    job: &SendNotification,
    now: UnixMillis,
    state: &str,
) -> Result<bool, AlertError> {
    let id = job.event_id;
    let claimed = sqlx::query(
        "UPDATE market_alerts_notifications SET state=$1,attempts=attempts+$2,
            updated_at=$3,next_attempt_at=NULL WHERE event_id=$4 AND state='pending' AND attempts+1=$5",
    )
    .bind(state)
    .bind(i64::from(state == "sending"))
    .bind(now.0)
    .bind(id)
    .bind(i64::from(job.attempt))
    .execute(db.pool())
    .await?;

    Ok(claimed.rows_affected() == 1)
}

pub(crate) async fn finish(
    db: &Database,
    job: &SendNotification,
    correlation: Uuid,
    (started, now): (UnixMillis, UnixMillis),
    state: &str,
    code: Option<&str>,
    due: Option<UnixMillis>,
) -> Result<Option<String>, AlertError> {
    let mut tx = db.begin().await?;
    let outcome: Option<String> = sqlx::query_scalar(
        "UPDATE market_alerts_notifications SET state=CASE WHEN $1='pending' AND pause_enabled=0 THEN 'cancelled' ELSE $2 END,
            last_error=$3,updated_at=$4,next_attempt_at=$5 WHERE event_id=$6 AND attempts=$7 AND state='sending' RETURNING state",
    )
    .bind(state)
    .bind(state)
    .bind(code)
    .bind(started.0)
    .bind(due.map(|t| t.0))
    .bind(job.event_id)
    .bind(i64::from(job.attempt))
    .fetch_optional(&mut *tx)
    .await?;
    let Some(outcome) = outcome else {
        // The owner's account was deleted while the message was in flight (ADR 0025): there is
        // nothing left to record. Any other mismatch stays an error, so a result is never lost.
        let exists: bool = sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM market_alerts_notifications WHERE event_id = $1)",
        )
        .bind(job.event_id)
        .fetch_one(&mut *tx)
        .await?;
        if exists {
            return Err(AlertError::Storage("notification result not saved".into()));
        }
        return Ok(None);
    };

    if let Some(due) = due.filter(|_| outcome == "pending") {
        SendNotification {
            event_id: job.event_id,
            attempt: job.attempt + 1,
        }
        .enqueue(&mut tx, correlation, now, due)
        .await?;
    }
    tx.commit().await.map_err(StorageError::from)?;

    Ok(Some(outcome))
}

pub(crate) async fn sent_alert(
    db: &Database,
    user: DiscordUserId,
    event: i64,
) -> Result<AlertId, AlertError> {
    let owner = user.to_db().map_err(|_| AlertError::NotFound)?;
    sqlx::query_scalar(
        "SELECT e.alert_id FROM market_alerts_events e
            JOIN market_alerts_notifications n USING(event_id) JOIN market_alerts_alerts a USING(alert_id)
            WHERE e.event_id=$1 AND e.owner_id=$2 AND a.owner_id=e.owner_id AND a.status!='deleted' AND n.state='sent'",
    )
    .bind(event)
    .bind(owner)
    .fetch_optional(db.pool())
    .await?
    .map(AlertId)
    .ok_or(AlertError::NotFound)
}

pub(crate) async fn validate_pause(
    tx: &mut Connection,
    id: AlertId,
    event: i64,
) -> Result<(), AlertError> {
    let valid: bool = sqlx::query_scalar(
        "SELECT EXISTS(
             SELECT 1 FROM market_alerts_notifications n JOIN market_alerts_events e USING(event_id)
             WHERE n.event_id=$1 AND e.alert_id=$2 AND n.state='sent' AND n.pause_enabled=1
             AND n.event_id=(SELECT MAX(event_id) FROM market_alerts_events
                             WHERE alert_id=$3 AND outcome='triggered'))",
    )
    .bind(event)
    .bind(id.0)
    .bind(id.0)
    .fetch_one(tx)
    .await?;
    if !valid {
        return Err(AlertError::Validation(
            "This alert has changed. Run /eve-list-alerts to review it.".into(),
        ));
    }

    Ok(())
}

pub(crate) async fn cancel(tx: &mut Connection, id: AlertId) -> Result<(), AlertError> {
    sqlx::query(
        "UPDATE market_alerts_notifications SET pause_enabled=0,
                state=CASE WHEN state='pending' THEN 'cancelled' ELSE state END
                WHERE event_id IN (SELECT event_id FROM market_alerts_events WHERE alert_id=$1)",
    )
    .bind(id.0)
    .execute(tx)
    .await?;

    Ok(())
}
