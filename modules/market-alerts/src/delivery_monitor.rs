//! Work-verification evidence for notification delivery (Phase 9, ADR 0026). Read-only SQL over
//! events and notification rows: it holds no sink, so sampling can never send a message.

use std::collections::BTreeMap;

use futures_util::future::BoxFuture;
use kernel::{
    ErrorCategory, Outcome, PortError, ReasonCode, Stage, StageEvidence, StageEvidenceProvider,
    UnixMillis,
};
use platform_storage::Database;

use crate::delivery::WORKER_TIMEOUT_MS;
use crate::AlertError;

/// Outcomes and finished rows are counted over this trailing window.
const WINDOW_MS: i64 = 24 * 60 * 60 * 1000;

pub struct DeliveryMonitor {
    db: Database,
}

impl DeliveryMonitor {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }
}

fn count(n: i64) -> u64 {
    u64::try_from(n).unwrap_or(0)
}

impl DeliveryMonitor {
    async fn evidence(&self, cutoff: UnixMillis) -> Result<StageEvidence, AlertError> {
        let now = cutoff.as_i64();
        let window_start = now.saturating_sub(WINDOW_MS);
        let mut outstanding: BTreeMap<ReasonCode, u64> = BTreeMap::new();
        let mut oldest: Option<i64> = None;
        let mut add = |reason: ReasonCode, n: u64, due: Option<i64>| {
            *outstanding.entry(reason).or_default() += n;
            if let Some(due) = due {
                oldest = Some(oldest.map_or(due, |o| o.min(due)));
            }
        };

        // Open rows. A first attempt is due when queued, a retry at its stored deadline, and a
        // claim or block repair is stuck once it outlives the worker timeout.
        let open: Vec<(String, bool, i64, i64)> = sqlx::query_as(
            "SELECT state,
                    CASE WHEN state = 'pending'
                         THEN COALESCE(next_attempt_at, updated_at) <= $1
                         ELSE updated_at + $2 <= $1 END,
                    COUNT(*),
                    MIN(CASE WHEN state = 'pending' THEN COALESCE(next_attempt_at, updated_at)
                             ELSE updated_at + $2 END)
             FROM market_alerts_notifications
             WHERE state IN ('pending', 'sending', 'blocking')
             GROUP BY 1, 2",
        )
        .bind(now)
        .bind(WORKER_TIMEOUT_MS)
        .fetch_all(self.db.pool())
        .await?;
        let mut open_total = 0u64;
        for (state, due, n, since) in open {
            let n = count(n);
            open_total += n;
            match (state.as_str(), due) {
                ("pending", true) => add(ReasonCode::DeliveryOverdue, n, Some(since)),
                ("pending", false) => add(ReasonCode::DeliveryRetryScheduled, n, None),
                ("sending", true) => add(ReasonCode::DeliveryStuckSending, n, Some(since)),
                ("blocking", true) => add(ReasonCode::DeliveryBlockedAccount, n, Some(since)),
                _ => add(ReasonCode::DeliveryInFlight, n, None),
            }
        }

        // Eligible events without any delivery row: the row is committed with the event, so a
        // missing one means the crossing would never be sent.
        let (missing, missing_since): (i64, Option<i64>) = sqlx::query_as(
            "SELECT COUNT(*), MIN(e.created_at)
             FROM market_alerts_events e
             LEFT JOIN market_alerts_notifications n ON n.event_id = e.event_id
             WHERE e.created_at >= $1 AND e.delivery = 'pending' AND e.outcome = 'triggered'
               AND n.event_id IS NULL",
        )
        .bind(window_start)
        .fetch_one(self.db.pool())
        .await?;
        if missing > 0 {
            add(
                ReasonCode::DeliveryRowMissing,
                count(missing),
                missing_since,
            );
        }

        // Recorded outcomes, each event once however many attempts it took.
        let finished: Vec<(String, String, i64)> = sqlx::query_as(
            "SELECT state,
                    CASE WHEN last_error = 'unconfirmed' THEN 'unconfirmed'
                         WHEN last_error IN ('50278', '50007', 'permission_denied',
                                             'invalid_destination') THEN 'rejected'
                         ELSE 'other' END,
                    COUNT(*)
             FROM market_alerts_notifications
             WHERE state IN ('sent', 'failed', 'cancelled', 'suppressed_no_consent',
                             'suppressed_blocked')
               AND updated_at >= $1
             GROUP BY 1, 2",
        )
        .bind(window_start)
        .fetch_all(self.db.pool())
        .await?;
        let mut outcomes: BTreeMap<Outcome, u64> = BTreeMap::new();
        let mut current = 0u64;
        for (state, class, n) in finished {
            let n = count(n);
            current += n;
            let outcome = match (state.as_str(), class.as_str()) {
                ("sent", _) => Outcome::Sent,
                ("cancelled", _) => Outcome::Cancelled,
                ("failed", "unconfirmed") => Outcome::Unconfirmed,
                ("failed", "rejected") => Outcome::Rejected,
                ("failed", _) => Outcome::Failed,
                _ => Outcome::Suppressed,
            };
            *outcomes.entry(outcome).or_default() += n;
        }
        // Crossings that never became deliveries (cooldown, no consent, blocked) are outcomes too.
        let suppressed: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM market_alerts_events
             WHERE created_at >= $1
               AND delivery IN ('suppressed_cooldown', 'suppressed_no_consent', 'suppressed_blocked')",
        )
        .bind(window_start)
        .fetch_one(self.db.pool())
        .await?;
        if suppressed > 0 {
            *outcomes.entry(Outcome::Suppressed).or_default() += count(suppressed);
        }
        // Crossings by creation time, whatever became of them: the number an operator compares
        // with alerts firing, not with deliveries finishing.
        let crossings: i64 =
            sqlx::query_scalar("SELECT COUNT(*) FROM market_alerts_events WHERE created_at >= $1")
                .bind(window_start)
                .fetch_one(self.db.pool())
                .await?;
        let last_success: Option<i64> = sqlx::query_scalar(
            "SELECT MAX(updated_at) FROM market_alerts_notifications WHERE state = 'sent'",
        )
        .fetch_one(self.db.pool())
        .await?;

        Ok(StageEvidence {
            crossings: Some(count(crossings)),
            due_units: BTreeMap::new(),
            observed_at: cutoff,
            expected: current + open_total + count(missing),
            current,
            outstanding,
            oldest_due_since: oldest.map(UnixMillis),
            last_success: last_success.map(UnixMillis),
            outcomes,
        })
    }
}

impl StageEvidenceProvider for DeliveryMonitor {
    fn stage(&self) -> Stage {
        Stage::Delivery
    }

    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
        Box::pin(async move {
            self.evidence(cutoff)
                .await
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))
        })
    }
}

#[cfg(test)]
mod tests {
    use kernel::{Clock, PriceSide};

    use super::*;
    use crate::testkit::{market, rig, user, Rig, START};
    use crate::{AlertId, AlertSpec, Direction, Threshold};
    use kernel::{Isk, Scope};

    const MIN: i64 = 60_000;

    struct D {
        r: Rig,
        mon: DeliveryMonitor,
        alert: AlertId,
    }

    async fn setup() -> D {
        let r = rig().await;
        let alert = r
            .service
            .create(
                user(1),
                AlertSpec {
                    market: market(),
                    scope: Scope::Region,
                    side: PriceSide::Sell,
                    threshold: Threshold::absolute(Isk::from_hundredths(100), Direction::Above)
                        .unwrap(),
                    repeat: true,
                },
            )
            .await
            .unwrap();
        let mon = DeliveryMonitor::new(r.t.db.clone());
        D { r, mon, alert }
    }

    impl D {
        fn now(&self) -> i64 {
            self.r.clock.now().as_i64()
        }

        /// A recorded crossing. Returns the event id.
        async fn event(&self, key: &str, outcome: &str, delivery: &str, created_at: i64) -> i64 {
            sqlx::query_scalar(
                "INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price,
                    observed_at, delivery, created_at) VALUES ($1, $2, 1, $3, 150, $4, $5, $6)
                 RETURNING event_id",
            )
            .bind(key)
            .bind(self.alert.0)
            .bind(outcome)
            .bind(created_at)
            .bind(delivery)
            .bind(created_at)
            .fetch_one(self.r.t.db.pool())
            .await
            .unwrap()
        }

        async fn note(
            &self,
            event: i64,
            state: &str,
            attempts: i64,
            updated_at: i64,
            next: Option<i64>,
            error: Option<&str>,
        ) {
            sqlx::query(
                "INSERT INTO market_alerts_notifications
                 (event_id, state, attempts, updated_at, next_attempt_at, last_error)
                 VALUES ($1, $2, $3, $4, $5, $6)",
            )
            .bind(event)
            .bind(state)
            .bind(attempts)
            .bind(updated_at)
            .bind(next)
            .bind(error)
            .execute(self.r.t.db.pool())
            .await
            .unwrap();
        }

        /// An eligible event with one delivery row.
        async fn delivery(
            &self,
            key: &str,
            state: &str,
            updated_at: i64,
            next: Option<i64>,
            error: Option<&str>,
        ) -> i64 {
            let id = self.event(key, "triggered", "pending", updated_at).await;
            let attempts = i64::from(state != "pending");
            self.note(id, state, attempts, updated_at, next, error)
                .await;
            id
        }

        async fn evidence(&self) -> StageEvidence {
            self.mon.collect(self.r.clock.now()).await.unwrap()
        }
    }

    fn only(reason: ReasonCode, n: u64) -> BTreeMap<ReasonCode, u64> {
        BTreeMap::from([(reason, n)])
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_crossings_expect_nothing() {
        let d = setup().await;
        let e = d.evidence().await;
        assert_eq!((e.expected, e.current), (0, 0));
        assert!(e.outcomes.is_empty());
        assert_eq!(e.oldest_due_since, None);
        assert_eq!(e.last_success, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_queued_first_attempt_is_due_from_its_queue_time() {
        let d = setup().await;
        let queued = d.now() - 7 * MIN;
        d.delivery("k1", "pending", queued, None, None).await;
        let e = d.evidence().await;
        assert_eq!((e.expected, e.current), (1, 0));
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryOverdue, 1));
        assert_eq!(e.oldest_due_since, Some(UnixMillis(queued)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_event_without_a_delivery_row_is_missing() {
        let d = setup().await;
        let created = d.now() - 2 * MIN;
        d.event("k1", "triggered", "pending", created).await;
        // Cooldown and suppressed crossings are not deliveries, so they are never "missing".
        d.event("k2", "cooldown", "suppressed_cooldown", created)
            .await;
        d.event("k3", "triggered", "suppressed_no_consent", created)
            .await;
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryRowMissing, 1));
        assert_eq!(e.oldest_due_since, Some(UnixMillis(created)));
        assert_eq!(e.outcomes[&Outcome::Suppressed], 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_future_retry_is_waiting_and_a_past_one_is_overdue() {
        let d = setup().await;
        let now = d.now();
        d.delivery(
            "k1",
            "pending",
            now - 10 * MIN,
            Some(now + 4_000),
            Some("temporary"),
        )
        .await;
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryRetryScheduled, 1));
        assert_eq!(e.oldest_due_since, None, "a scheduled retry is not overdue");

        d.r.clock.advance(std::time::Duration::from_secs(10));
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryOverdue, 1));
        assert_eq!(e.oldest_due_since, Some(UnixMillis(now + 4_000)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_claim_is_in_flight_until_it_outlives_the_worker_timeout() {
        let d = setup().await;
        let claimed = d.now();
        d.delivery("k1", "sending", claimed, None, None).await;
        // Startup recovery treats a claim of at least 45 seconds as abandoned; so does this.
        d.r.clock.advance(std::time::Duration::from_millis(44_999));
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryInFlight, 1));
        assert_eq!(e.oldest_due_since, None);
        d.r.clock.advance(std::time::Duration::from_millis(1));
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryStuckSending, 1));
        assert_eq!(e.oldest_due_since, Some(UnixMillis(claimed + 45_000)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_block_repair_that_never_finishes_is_reported() {
        let d = setup().await;
        let started = d.now() - 5 * MIN;
        d.delivery("k1", "blocking", started, None, Some("50007"))
            .await;
        let e = d.evidence().await;
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryBlockedAccount, 1));
        assert_eq!(e.oldest_due_since, Some(UnixMillis(started + 45_000)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn every_terminal_outcome_is_counted_once_and_separately() {
        let d = setup().await;
        let t = d.now() - 10 * MIN;
        // A retried send that finally succeeded: two attempts, one outcome.
        let id = d.event("sent", "triggered", "pending", t).await;
        d.note(id, "sent", 2, t, None, Some("temporary")).await;
        d.delivery("failed", "failed", t, None, Some("unknown"))
            .await;
        d.delivery("exhausted", "failed", t, None, Some("temporary"))
            .await;
        d.delivery("unconfirmed", "failed", t, None, Some("unconfirmed"))
            .await;
        d.delivery("blocked", "failed", t, None, Some("50007"))
            .await;
        d.delivery("cancelled", "cancelled", t, None, None).await;
        d.delivery("nc", "suppressed_no_consent", t, None, None)
            .await;
        let e = d.evidence().await;
        assert_eq!((e.expected, e.current), (7, 7));
        assert!(e.outstanding.is_empty());
        assert_eq!(
            e.outcomes,
            BTreeMap::from([
                (Outcome::Sent, 1),
                (Outcome::Failed, 2),
                (Outcome::Unconfirmed, 1),
                (Outcome::Rejected, 1),
                (Outcome::Cancelled, 1),
                (Outcome::Suppressed, 1),
            ])
        );
        assert_eq!(e.last_success, Some(UnixMillis(t)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn crossings_follow_when_the_event_was_created_not_when_delivery_finished() {
        let d = setup().await;
        let now = d.now();
        // Created in the window and still unfinished: a crossing, though it has no outcome yet.
        d.delivery("pending", "pending", now - 2 * MIN, None, None)
            .await;
        // Created and delivered in the window.
        d.delivery("sent", "sent", now - 3 * MIN, None, None).await;
        // A crossing the cooldown suppressed never gets a delivery row.
        d.event("cooldown", "cooldown", "suppressed_cooldown", now - 4 * MIN)
            .await;
        // Created two days ago, delivered one minute ago: an outcome of the window, not a
        // crossing of it.
        let old = d
            .event("old", "triggered", "pending", now - 48 * 60 * MIN)
            .await;
        d.note(old, "sent", 1, now - MIN, None, None).await;
        let e = d.evidence().await;
        assert_eq!(e.crossings, Some(3));
        assert_eq!(
            e.outcomes.get(&Outcome::Sent),
            Some(&2),
            "finished in window"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_crossings_is_a_count_of_zero() {
        let d = setup().await;
        assert_eq!(d.evidence().await.crossings, Some(0));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rows_older_than_the_window_are_not_counted() {
        let d = setup().await;
        let old = d.now() - 25 * 60 * MIN;
        d.delivery("old", "failed", old, None, Some("unknown"))
            .await;
        d.delivery("pending-old", "pending", old, None, None).await;
        let e = d.evidence().await;
        assert!(e.outcomes.is_empty());
        assert_eq!(e.current, 0);
        assert_eq!(
            e.outstanding,
            only(ReasonCode::DeliveryOverdue, 1),
            "unfinished work stays visible however old it is"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_overdue_delivery_stands_out_among_finished_ones() {
        let d = setup().await;
        let now = d.now();
        for i in 0..5 {
            d.delivery(&format!("s{i}"), "sent", now - MIN, None, None)
                .await;
        }
        d.delivery("late", "pending", now - 6 * MIN, None, None)
            .await;
        let e = d.evidence().await;
        assert_eq!((e.expected, e.current), (6, 5));
        assert_eq!(e.outstanding, only(ReasonCode::DeliveryOverdue, 1));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn collecting_evidence_writes_nothing_and_sends_nothing() {
        let d = setup().await;
        let now = d.now();
        d.delivery("late", "pending", now - 6 * MIN, None, None)
            .await;
        d.event("missing", "triggered", "pending", now - 6 * MIN)
            .await;
        let queries: [&'static str; 6] = [
            "SELECT COUNT(*) FROM outbox",
            "SELECT COUNT(*) FROM market_alerts_events",
            "SELECT COUNT(*) FROM market_alerts_notifications",
            "SELECT COALESCE(SUM(attempts * 7 + updated_at), 0)::bigint FROM market_alerts_notifications",
            "SELECT COUNT(*) FROM job_executions",
            "SELECT COUNT(*) FROM scheduled_jobs",
        ];
        let snapshot = |db: Database| async move {
            let mut v = Vec::new();
            for q in queries {
                let n: i64 = sqlx::query_scalar(q).fetch_one(db.pool()).await.unwrap();
                v.push(n);
            }
            v
        };
        let before = snapshot(d.r.t.db.clone()).await;
        d.evidence().await;
        d.evidence().await;
        assert_eq!(snapshot(d.r.t.db.clone()).await, before);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_open_row_query_uses_the_state_index() {
        let d = setup().await;
        let plan = crate::testkit::plan(
            &d.r.t.db,
            "SELECT state, COUNT(*) FROM market_alerts_notifications
             WHERE state IN ('pending', 'sending', 'blocking') GROUP BY 1",
        )
        .await;
        assert!(
            plan.iter()
                .any(|l| l.contains("ix_market_alerts_notifications_state")),
            "{plan:?}"
        );
        let plan = crate::testkit::plan(
            &d.r.t.db,
            "SELECT COUNT(*) FROM market_alerts_events
             WHERE created_at >= 1 AND delivery IN ('suppressed_cooldown')",
        )
        .await;
        assert!(
            plan.iter()
                .any(|l| l.contains("ix_market_alerts_events_created")),
            "{plan:?}"
        );
        let _ = START;
    }
}
