//! Evaluates the active alerts of one market against the current shared data (master prompt
//! 10.5, 11.3). Every market event is only a trigger: the evaluator always reads the latest
//! snapshot and baseline, so duplicate, late or reordered events cannot move an alert backwards.
//!
//! Safety under concurrency and retries:
//! - an observation older than the newest one an alert has evaluated is rejected;
//! - the state write is a compare-and-set on the alert's version, and the event key is derived
//!   from that version, so two workers can never record the same crossing twice;
//! - state, completion and the event commit in one transaction.

use std::collections::HashMap;
use std::sync::Arc;

use kernel::{
    BaselineView, Clock, Freshness, JobContext, MarketId, MarketView, NotificationPermission,
    NotificationPolicy, PriceObservation, PriceSide, Scope,
};
use platform_storage::{Database, StorageError};

use crate::demand::DemandSync;
use crate::domain::{deviation_percent, Alert, Evaluation};
use crate::model::{AlertEvent, AlertId, Delivery, StoredAlert};
use crate::{store, AlertError};

/// Version conflicts tolerated per alert before the job is retried.
const MAX_ATTEMPTS: usize = 5;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct EvaluationReport {
    pub evaluated: usize,
    pub triggered: usize,
    pub suppressed: usize,
    /// Alerts left untouched: missing, stale or older data.
    pub skipped: usize,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Outcome {
    Triggered,
    Suppressed,
    Unchanged,
    Skipped,
}

/// Crossings this process has recorded, for metrics.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct EvaluationCounts {
    pub triggered: u64,
    pub suppressed: u64,
}

pub struct Evaluator {
    triggered: std::sync::atomic::AtomicU64,
    suppressed: std::sync::atomic::AtomicU64,
    db: Database,
    view: Arc<dyn MarketView>,
    policy: Arc<dyn NotificationPolicy>,
    demand: Arc<DemandSync>,
    clock: Arc<dyn Clock>,
}

impl Evaluator {
    #[must_use]
    pub fn new(
        db: Database,
        view: Arc<dyn MarketView>,
        policy: Arc<dyn NotificationPolicy>,
        demand: Arc<DemandSync>,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            triggered: std::sync::atomic::AtomicU64::default(),
            suppressed: std::sync::atomic::AtomicU64::default(),
            db,
            view,
            policy,
            demand,
            clock,
        }
    }

    #[must_use]
    pub fn counts(&self) -> EvaluationCounts {
        use std::sync::atomic::Ordering::Relaxed;
        EvaluationCounts {
            triggered: self.triggered.load(Relaxed),
            suppressed: self.suppressed.load(Relaxed),
        }
    }

    /// Evaluates every active alert on `market`. Safe to repeat and to run concurrently.
    pub async fn evaluate_market(
        &self,
        market: MarketId,
        ctx: &JobContext,
    ) -> Result<EvaluationReport, AlertError> {
        let alerts = {
            let mut conn = self.db.pool().acquire().await?;
            store::active_for_market(&mut conn, market).await?
        };
        let mut prices: HashMap<(Scope, PriceSide), PriceObservation> = HashMap::new();
        let mut baselines: HashMap<u32, Option<BaselineView>> = HashMap::new();
        let mut report = EvaluationReport::default();
        for alert in alerts {
            if ctx.cancel.is_cancelled() {
                break;
            }
            let spec = &alert.spec;
            let key = (spec.scope, spec.side);
            let price = match prices.get(&key) {
                Some(p) => *p,
                None => {
                    let p = self.view.price(market, spec.scope, spec.side).await?;
                    prices.insert(key, p);
                    p
                }
            };
            let baseline = match spec.threshold.window_days() {
                None => None,
                Some(days) => match baselines.get(&days) {
                    Some(b) => *b,
                    None => {
                        let b = self.view.baseline(market, days).await?;
                        baselines.insert(days, b);
                        b
                    }
                },
            };
            let id = alert.id;
            let outcome = self
                .evaluate_alert(alert, price, baseline, ctx.correlation_id)
                .await?;
            match outcome {
                Outcome::Triggered => {
                    report.triggered += 1;
                    self.triggered
                        .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                }
                Outcome::Suppressed => {
                    report.suppressed += 1;
                    self.suppressed
                        .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                }
                Outcome::Unchanged => {}
                Outcome::Skipped => report.skipped += 1,
            }
            if outcome != Outcome::Skipped {
                report.evaluated += 1;
            }
            tracing::debug!(alert = id.0, ?outcome, correlation_id = %ctx.correlation_id, "alert evaluated");
        }
        Ok(report)
    }

    async fn evaluate_alert(
        &self,
        mut alert: StoredAlert,
        mut price: PriceObservation,
        mut baseline: Option<BaselineView>,
        correlation: uuid::Uuid,
    ) -> Result<Outcome, AlertError> {
        for _ in 0..MAX_ATTEMPTS {
            // Stale or missing data never triggers and never re-arms (master prompt 9.6).
            let (Freshness::Fresh, Some(observed_at), Some(current)) =
                (price.freshness, price.observed_at, price.price)
            else {
                // A fresh snapshot without a price in this scope is normal. Record that it was
                // handled so monitoring does not read the alert as stalled.
                if let (Freshness::Fresh, Some(observed_at), None) =
                    (price.freshness, price.observed_at, price.price)
                {
                    let mut conn = self.db.pool().acquire().await?;
                    store::record_unusable(&mut conn, alert.id, observed_at).await?;
                }
                return Ok(Outcome::Skipped);
            };
            let average = baseline.map(|b| b.average);
            if alert
                .last_observed_at
                .is_some_and(|newest| observed_at < newest)
            {
                return Ok(Outcome::Skipped);
            }
            let now = self.clock.now();
            let mut domain = Alert::restore(
                alert.spec.threshold,
                alert.spec.repeat,
                alert.cooldown_ms,
                alert.hysteresis,
                alert.state,
            )
            .map_err(|_| AlertError::Storage("stored alert rule is invalid".into()))?;
            let result = domain.evaluate(Some(current), average, now.as_i64());
            if result == Evaluation::Unavailable {
                return Ok(Outcome::Skipped);
            }
            let state = domain.state();
            // Even a no-op average decision must invalidate older in-flight reads:
            // a new baseline can leave the order timestamp unchanged.
            if average.is_none()
                && result == Evaluation::Unchanged
                && state == alert.state
                && alert.last_observed_at == Some(observed_at)
            {
                return Ok(Outcome::Unchanged);
            }
            let delivery = match result {
                Evaluation::Triggered => Some(self.delivery_for(&alert).await?),
                Evaluation::Suppressed => Some(Delivery::SuppressedCooldown),
                Evaluation::Unchanged | Evaluation::Unavailable => None,
            };
            let mut tx = self.db.begin().await?;
            let written = store::write_evaluation(
                &mut tx,
                alert.id,
                alert.version,
                state,
                observed_at,
                baseline.map(|b| b.computed_at),
                now,
            )
            .await?;
            if !written {
                drop(tx);
                let mut conn = self.db.pool().acquire().await?;
                match store::get(&mut conn, alert.id).await? {
                    Some(fresh) if fresh.status == crate::model::Status::Active => {
                        drop(conn);
                        alert = fresh;
                        let spec = &alert.spec;
                        price = self.view.price(spec.market, spec.scope, spec.side).await?;
                        baseline = match spec.threshold.window_days() {
                            Some(days) => self.view.baseline(spec.market, days).await?,
                            None => None,
                        };
                        continue;
                    }
                    // Paused, deleted or completed meanwhile: nothing to evaluate.
                    _ => return Ok(Outcome::Skipped),
                }
            }
            if let Some(delivery) = delivery {
                let event = AlertEvent {
                    alert: alert.id,
                    owner: alert.owner,
                    triggered: result == Evaluation::Triggered,
                    price: current,
                    baseline: average,
                    deviation: average.and_then(|a| deviation_percent(current, a)),
                    observed_at,
                    delivery,
                    created_at: now,
                };
                // The version this write produced is unique per alert, so is the key.
                let key = event_key(alert.id, alert.version + 1);
                let inserted = store::insert_event(&mut tx, &key, &event).await?;
                if let Some(id) = inserted.filter(|_| delivery == Delivery::Pending) {
                    crate::store::notifications::queue(&mut tx, id, correlation, now).await?;
                }
            }
            tx.commit().await.map_err(StorageError::from)?;
            if state.completed {
                // A one-time alert is done: stop collecting for it.
                self.demand.sync(alert.id).await?;
            }
            return Ok(match result {
                Evaluation::Triggered => Outcome::Triggered,
                Evaluation::Suppressed => Outcome::Suppressed,
                Evaluation::Unchanged | Evaluation::Unavailable => Outcome::Unchanged,
            });
        }
        Err(AlertError::Contended)
    }

    async fn delivery_for(&self, alert: &StoredAlert) -> Result<Delivery, AlertError> {
        Ok(match self.policy.permission(alert.owner).await? {
            NotificationPermission::Allowed => Delivery::Pending,
            NotificationPermission::NoConsent => Delivery::SuppressedNoConsent,
            NotificationPermission::Blocked => Delivery::SuppressedBlocked,
        })
    }
}

fn event_key(alert: AlertId, version: i64) -> String {
    format!("alert:{}:v{}", alert.0, version)
}
