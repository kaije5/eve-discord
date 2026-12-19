//! Work-verification evidence for alert evaluation (Phase 9, ADR 0026).

use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    DemandAudit, DemandedMarket, ErrorCategory, MarketId, MarketInputs, PortError, ReasonCode,
    RegionId, Stage, StageEvidence, StageEvidenceProvider, TypeId, UnixMillis,
};
use platform_storage::Database;

use crate::model::HOLDER_PREFIX;
use crate::AlertError;

pub struct EvaluationMonitor {
    pub(crate) db: Database,
    pub(crate) inputs: Arc<dyn MarketInputs>,
    pub(crate) holds: Arc<dyn DemandAudit>,
    pub(crate) freshness_limit: Duration,
    pub(crate) unproven_since: UnixMillis,
}

impl EvaluationMonitor {
    #[must_use]
    pub fn new(
        db: Database,
        inputs: Arc<dyn MarketInputs>,
        holds: Arc<dyn DemandAudit>,
        freshness_limit: Duration,
        unproven_since: UnixMillis,
    ) -> Self {
        Self {
            db,
            inputs,
            holds,
            freshness_limit,
            unproven_since,
        }
    }
}

/// One group of active alerts that share a market, kind, window and coverage proof.
struct Group {
    market: MarketId,
    window: Option<u32>,
    covered_observed_at: Option<i64>,
    covered_baseline_revision: Option<i64>,
    covered_inputs_valid: Option<i64>,
    count: u64,
    /// Earliest `updated_at`: the activation or last evaluation of the group's oldest alert.
    since: i64,
}

impl Group {
    /// Identity of this group's outstanding work for one reason: the market, window and the
    /// coverage the alerts hold. It changes when the work changes (an evaluation advances the
    /// coverage) and not when a newer snapshot arrives for work that is still unfinished.
    fn unit(&self, reason: ReasonCode) -> u64 {
        let part = |v: Option<i64>| v.unwrap_or(-1);
        kernel::due_unit_id(&[
            i64::from(self.market.region.get()),
            i64::from(self.market.type_id.get()),
            part(self.window.map(i64::from)),
            part(self.covered_observed_at),
            part(self.covered_baseline_revision),
            part(self.covered_inputs_valid),
            reason as i64,
        ])
    }
}

type GroupRow = (
    i64,
    i64,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    i64,
    i64,
    Option<i64>,
);

fn out_of_range() -> AlertError {
    AlertError::Storage("stored alert has an out-of-range value".into())
}

impl EvaluationMonitor {
    async fn evidence(&self, cutoff: UnixMillis) -> Result<StageEvidence, AlertError> {
        // One grouped read: the result is bounded by markets and proof states, not by alerts.
        let rows: Vec<GroupRow> = sqlx::query_as(
            "SELECT region_id, type_id, window_days, covered_observed_at,
                    covered_baseline_revision, covered_inputs_valid, COUNT(*), MIN(updated_at),
                    MAX(last_evaluated_at)
             FROM market_alerts_alerts WHERE status = 'active'
             GROUP BY region_id, type_id, window_days, covered_observed_at,
                      covered_baseline_revision, covered_inputs_valid
             ORDER BY region_id, type_id",
        )
        .fetch_all(self.db.pool())
        .await?;
        let mut last_success: Option<i64> = None;
        let mut groups = Vec::with_capacity(rows.len());
        for (region, type_id, window, cov_obs, cov_rev, valid, count, since, evaluated) in rows {
            last_success = last_success.max(evaluated);
            groups.push(Group {
                market: MarketId {
                    region: RegionId::new(u32::try_from(region).map_err(|_| out_of_range())?),
                    type_id: TypeId::new(u32::try_from(type_id).map_err(|_| out_of_range())?),
                },
                window: window
                    .map(|w| u32::try_from(w).map_err(|_| out_of_range()))
                    .transpose()?,
                covered_observed_at: cov_obs,
                covered_baseline_revision: cov_rev,
                covered_inputs_valid: valid,
                count: u64::try_from(count).map_err(|_| out_of_range())?,
                since,
            });
        }

        let states: HashMap<MarketId, DemandedMarket> = self
            .inputs
            .demanded()
            .await?
            .into_iter()
            .map(|m| (m.market, m))
            .collect();
        let held: HashMap<MarketId, u64> = self
            .holds
            .holder_counts(HOLDER_PREFIX.to_owned())
            .await?
            .into_iter()
            .collect();
        // Active alerts beyond the holds that exist have lost their demand: nothing collects
        // for them. Which alert is short does not matter, only how many.
        let mut wanted: HashMap<MarketId, u64> = HashMap::new();
        for g in &groups {
            *wanted.entry(g.market).or_default() += g.count;
        }
        let mut missing: HashMap<MarketId, u64> = wanted
            .iter()
            .map(|(m, w)| (*m, w.saturating_sub(held.get(m).copied().unwrap_or(0))))
            .collect();

        let mut expected = 0u64;
        let mut current = 0u64;
        let mut outstanding: BTreeMap<ReasonCode, u64> = BTreeMap::new();
        let mut oldest: Option<i64> = None;
        let mut due_units: BTreeMap<u64, UnixMillis> = BTreeMap::new();
        // `unit` names the work (a group of alerts in one coverage state, for one reason) so the
        // sampler can tell the same unfinished work from new work on the next sample.
        let mut add = |reason: ReasonCode, n: u64, due: Option<(i64, u64)>| {
            *outstanding.entry(reason).or_default() += n;
            if let Some((due, unit)) = due {
                oldest = Some(oldest.map_or(due, |o| o.min(due)));
                due_units
                    .entry(unit)
                    .and_modify(|since| *since = UnixMillis((*since).as_i64().min(due)))
                    .or_insert(UnixMillis(due));
            }
        };
        for g in &groups {
            expected += g.count;
            let lost = {
                let m = missing.entry(g.market).or_default();
                let lost = g.count.min(*m);
                *m -= lost;
                lost
            };
            if lost > 0 {
                add(
                    ReasonCode::AlertDemandMissing,
                    lost,
                    Some((g.since, g.unit(ReasonCode::AlertDemandMissing))),
                );
            }
            let n = g.count - lost;
            if n == 0 {
                continue;
            }
            match self.classify(g, states.get(&g.market), cutoff) {
                Verdict::Current => current += n,
                Verdict::Waiting => add(ReasonCode::AlertWaitingInputs, n, None),
                Verdict::Due(reason, since) => add(reason, n, Some((since, g.unit(reason)))),
            }
        }
        Ok(StageEvidence {
            crossings: None,
            due_units,
            observed_at: cutoff,
            expected,
            current,
            outstanding,
            oldest_due_since: oldest.map(UnixMillis),
            last_success: last_success.map(UnixMillis),
            outcomes: BTreeMap::new(),
        })
    }

    fn classify(&self, g: &Group, state: Option<&DemandedMarket>, cutoff: UnixMillis) -> Verdict {
        let limit = i64::try_from(self.freshness_limit.as_millis()).unwrap_or(i64::MAX);
        let Some(snapshot) = state.and_then(|s| s.snapshot) else {
            return Verdict::Waiting;
        };
        if cutoff
            .as_i64()
            .saturating_sub(snapshot.observed_at.as_i64())
            > limit
        {
            return Verdict::Waiting;
        }
        let revision = match g.window {
            None => None,
            Some(w) => match state.and_then(|s| s.baselines.get(&w)) {
                Some(rev) => Some(*rev),
                None => return Verdict::Waiting,
            },
        };
        if g.covered_observed_at != Some(snapshot.observed_at.as_i64()) {
            return Verdict::Due(
                ReasonCode::AlertPending,
                g.since.max(snapshot.fetched_at.as_i64()),
            );
        }
        if g.covered_inputs_valid == Some(0) {
            return Verdict::Waiting;
        }
        match revision {
            Some(rev) if g.covered_baseline_revision != Some(rev.as_i64()) => {
                let mut since = g.since.max(rev.as_i64());
                if g.covered_baseline_revision.is_none() {
                    // No proof was ever recorded (evaluated before this feature existed): do not
                    // invent one, and do not blame the evaluator for time before monitoring.
                    since = since.max(self.unproven_since.as_i64());
                }
                Verdict::Due(ReasonCode::AlertBaselineOutdated, since)
            }
            _ => Verdict::Current,
        }
    }
}

enum Verdict {
    Current,
    Waiting,
    Due(ReasonCode, i64),
}

fn port_error(e: AlertError) -> PortError {
    match e {
        AlertError::Port(p) => p,
        other => PortError::new(ErrorCategory::TransientInfra, other.to_string()),
    }
}

impl StageEvidenceProvider for EvaluationMonitor {
    fn stage(&self) -> Stage {
        Stage::Evaluation
    }

    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
        Box::pin(async move { self.evidence(cutoff).await.map_err(port_error) })
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::sync::Mutex;

    use kernel::{Clock, DemandedMarket, PriceSide, ReasonCode, SnapshotState};

    use super::*;
    use crate::testkit::{ctx, market, rig, user, FakeInputs, Rig, START};
    use crate::{AlertId, AlertSpec, Direction, Threshold};
    use kernel::{Isk, Scope};
    use rust_decimal::Decimal;

    const FRESHNESS: Duration = Duration::from_secs(900);

    struct M {
        r: Rig,
        inputs: Arc<FakeInputs>,
        mon: EvaluationMonitor,
    }

    fn price_spec() -> AlertSpec {
        AlertSpec {
            market: market(),
            scope: Scope::Region,
            side: PriceSide::Sell,
            threshold: Threshold::absolute(Isk::from_hundredths(100), Direction::Above).unwrap(),
            repeat: true,
        }
    }

    fn average_spec() -> AlertSpec {
        AlertSpec {
            market: market(),
            scope: Scope::Region,
            side: PriceSide::Sell,
            threshold: Threshold::percentage(Decimal::from(15), Direction::Above, 7).unwrap(),
            repeat: true,
        }
    }

    async fn setup() -> M {
        let r = rig().await;
        let inputs = Arc::new(FakeInputs {
            demand: r.demand.clone(),
            markets: Mutex::new(Vec::new()),
        });
        let mon = EvaluationMonitor::new(
            r.t.db.clone(),
            inputs.clone(),
            inputs.clone(),
            FRESHNESS,
            UnixMillis(0),
        );
        M { r, inputs, mon }
    }

    impl M {
        /// A fresh snapshot of the market, observed and fetched at `at`, with baseline revision
        /// `baseline` for the 7-day window when given.
        fn publish(&self, at: i64, baseline: Option<i64>) {
            let mut m = self.inputs.markets.lock().unwrap();
            m.clear();
            m.push(DemandedMarket {
                market: market(),
                demand_since: UnixMillis(START),
                snapshot: Some(SnapshotState {
                    observed_at: UnixMillis(at),
                    fetched_at: UnixMillis(at),
                }),
                baselines: baseline
                    .map(|b| BTreeMap::from([(7, UnixMillis(b))]))
                    .unwrap_or_default(),
            });
        }

        async fn evaluate(&self) {
            self.r
                .evaluator
                .evaluate_market(market(), &ctx(self.r.clock.clone()))
                .await
                .unwrap();
        }

        async fn evidence(&self) -> StageEvidence {
            self.mon.collect(self.r.clock.now()).await.unwrap()
        }

        async fn sql(&self, q: &'static str, id: AlertId) {
            sqlx::query(q)
                .bind(id.0)
                .execute(self.r.t.db.pool())
                .await
                .unwrap();
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_active_alerts_expect_nothing() {
        let m = setup().await;
        m.publish(START, None);
        let e = m.evidence().await;
        assert_eq!((e.expected, e.current), (0, 0));
        assert_eq!(e.oldest_due_since, None);
        assert_eq!(e.last_success, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_evaluated_alert_is_current_and_repeats_change_nothing() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        assert_eq!(m.evidence().await.current, 0, "created, not yet evaluated");
        m.evaluate().await;
        let first = m.evidence().await;
        assert_eq!((first.expected, first.current), (1, 1));
        assert_eq!(first.oldest_due_since, None);
        assert_eq!(first.last_success, Some(UnixMillis(START)));
        m.evaluate().await; // a duplicate job
        assert_eq!(m.evidence().await, first);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_new_snapshot_makes_the_alert_pending_until_evaluated() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        m.r.clock.advance(Duration::from_secs(300));
        let later = START + 300_000;
        m.publish(later, None);
        let e = m.evidence().await;
        assert_eq!(e.current, 0);
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertPending, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(later)));
        m.r.view.set_price(PriceSide::Sell, Some(51), later, true);
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_newer_snapshot_cannot_hide_a_stalled_alert() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        for step in 1..=3 {
            m.r.clock.advance(Duration::from_secs(300));
            m.publish(START + step * 300_000, None);
            let e = m.evidence().await;
            assert_eq!((e.expected, e.current), (1, 0), "step {step}");
            assert_eq!(
                e.outstanding,
                BTreeMap::from([(ReasonCode::AlertPending, 1)])
            );
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_stalled_alert_is_visible_among_healthy_ones() {
        let m = setup().await;
        let a = m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.service.create(user(2), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 2);
        m.sql(
            "UPDATE market_alerts_alerts SET covered_observed_at = NULL WHERE alert_id = $1",
            a,
        )
        .await;
        let e = m.evidence().await;
        assert_eq!((e.expected, e.current), (2, 1));
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertPending, 1)])
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn due_work_is_named_so_the_same_work_can_be_followed_across_samples() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        assert!(m.evidence().await.due_units.is_empty(), "nothing is due");

        // A newer snapshot nobody evaluates: the alert is due, and a still newer one must not
        // change which work it is, only how young the provider thinks it is.
        m.r.clock.advance(Duration::from_secs(60));
        m.publish(START + 60_000, None);
        let first = m.evidence().await;
        assert_eq!(first.due_units.len(), 1);
        assert_eq!(
            first.due_units.values().min().copied(),
            first.oldest_due_since
        );
        m.r.clock.advance(Duration::from_secs(60));
        m.publish(START + 120_000, None);
        let second = m.evidence().await;
        assert_eq!(
            second.due_units.keys().collect::<Vec<_>>(),
            first.due_units.keys().collect::<Vec<_>>(),
            "same unfinished alert, same identity"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn different_unfinished_work_has_a_different_identity() {
        let m = setup().await;
        let a = m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.service.create(user(2), average_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.sql(
            "UPDATE market_alerts_alerts SET covered_observed_at = NULL WHERE alert_id = $1",
            a,
        )
        .await;
        let one = m.evidence().await;
        m.sql(
            "UPDATE market_alerts_alerts SET covered_observed_at = 7 WHERE alert_id = $1",
            a,
        )
        .await;
        let other = m.evidence().await;
        assert_ne!(
            one.due_units.keys().collect::<Vec<_>>(),
            other.due_units.keys().collect::<Vec<_>>()
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_baseline_only_change_invalidates_average_coverage() {
        let m = setup().await;
        m.r.service.create(user(1), average_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(110), START, true);
        m.r.view.set_baseline_revision(7, 100, START);
        m.publish(START, Some(START));
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);

        // Same snapshot, newer baseline revision (a new UTC day recomputed it).
        let revised = START + 60_000;
        m.r.clock.advance(Duration::from_secs(60));
        m.publish(START, Some(revised));
        let e = m.evidence().await;
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertBaselineOutdated, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(revised)));

        m.r.view.set_baseline_revision(7, 100, revised);
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_average_alert_waits_while_its_market_has_no_baseline() {
        let m = setup().await;
        m.r.service.create(user(1), average_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(110), START, true);
        m.publish(START, None);
        m.evaluate().await;
        let e = m.evidence().await;
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertWaitingInputs, 1)])
        );
        assert_eq!(e.oldest_due_since, None, "waiting is not overdue");
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_matching_order_is_waiting_not_a_stall() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, None, START, true);
        m.publish(START, None);
        assert_eq!(
            m.evidence().await.outstanding,
            BTreeMap::from([(ReasonCode::AlertPending, 1)]),
            "not evaluated yet"
        );
        m.evaluate().await;
        let e = m.evidence().await;
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertWaitingInputs, 1)])
        );
        assert_eq!(e.oldest_due_since, None);
        // An order appears in the next snapshot: the alert is pending again, then current.
        m.r.clock.advance(Duration::from_secs(300));
        m.publish(START + 300_000, None);
        assert_eq!(
            m.evidence()
                .await
                .outstanding
                .get(&ReasonCode::AlertPending),
            Some(&1)
        );
        m.r.view
            .set_price(PriceSide::Sell, Some(50), START + 300_000, true);
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn missing_or_stale_snapshots_are_waiting_and_belong_to_collection() {
        let m = setup().await;
        m.r.service.create(user(1), price_spec()).await.unwrap();
        m.inputs.markets.lock().unwrap().push(DemandedMarket {
            market: market(),
            demand_since: UnixMillis(START),
            snapshot: None,
            baselines: BTreeMap::new(),
        });
        assert_eq!(
            m.evidence().await.outstanding,
            BTreeMap::from([(ReasonCode::AlertWaitingInputs, 1)])
        );
        m.publish(START - 901_000, None);
        assert_eq!(
            m.evidence().await.outstanding,
            BTreeMap::from([(ReasonCode::AlertWaitingInputs, 1)]),
            "older than the freshness limit"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_active_alert_without_a_demand_hold_is_overdue_from_its_activation() {
        let m = setup().await;
        let id = m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);
        m.r.demand.holders.lock().unwrap().clear();
        let e = m.evidence().await;
        assert_eq!((e.expected, e.current), (1, 0));
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertDemandMissing, 1)])
        );
        assert!(e.oldest_due_since.is_some());
        let _ = id;
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn paused_completed_and_deleted_alerts_are_not_expected() {
        let m = setup().await;
        let a = m.r.service.create(user(1), price_spec()).await.unwrap();
        let b = m.r.service.create(user(2), price_spec()).await.unwrap();
        m.r.service.create(user(3), price_spec()).await.unwrap();
        m.publish(START, None);
        assert_eq!(m.evidence().await.expected, 3);
        m.r.service.pause(user(1), a).await.unwrap();
        m.r.service.delete(user(2), b).await.unwrap();
        assert_eq!(m.evidence().await.expected, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn resume_requires_a_fresh_evaluation() {
        let m = setup().await;
        let id = m.r.service.create(user(1), price_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(50), START, true);
        m.publish(START, None);
        m.evaluate().await;
        m.r.service.pause(user(1), id).await.unwrap();
        m.r.clock.advance(Duration::from_secs(30));
        m.r.service.resume(user(1), id).await.unwrap();
        let e = m.evidence().await;
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertPending, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(m.r.clock.now()));
        m.evaluate().await;
        assert_eq!(m.evidence().await.current, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rows_without_a_baseline_proof_are_pending_from_the_unproven_floor() {
        let m = setup().await;
        let id = m.r.service.create(user(1), average_spec()).await.unwrap();
        m.r.view.set_price(PriceSide::Sell, Some(110), START, true);
        m.r.view.set_baseline_revision(7, 100, START);
        m.publish(START, Some(START));
        m.evaluate().await;
        m.sql(
            "UPDATE market_alerts_alerts SET covered_baseline_revision = NULL WHERE alert_id = $1",
            id,
        )
        .await;
        let floor = START + 50_000;
        let mon = EvaluationMonitor::new(
            m.r.t.db.clone(),
            m.inputs.clone(),
            m.inputs.clone(),
            FRESHNESS,
            UnixMillis(floor),
        );
        m.r.clock.advance(Duration::from_secs(100));
        m.publish(START, Some(START));
        let e = mon.collect(m.r.clock.now()).await.unwrap();
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::AlertBaselineOutdated, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(floor)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_coverage_query_reads_only_the_active_alert_index() {
        let m = setup().await;
        let plan = crate::testkit::plan(
            &m.r.t.db,
            "SELECT region_id, type_id, window_days, covered_observed_at,
                    covered_baseline_revision, covered_inputs_valid, COUNT(*), MIN(updated_at),
                    MAX(last_evaluated_at)
             FROM market_alerts_alerts WHERE status = 'active'
             GROUP BY region_id, type_id, window_days, covered_observed_at,
                      covered_baseline_revision, covered_inputs_valid
             ORDER BY region_id, type_id",
        )
        .await;
        assert!(
            plan.iter()
                .any(|l| l.contains("ix_market_alerts_alerts_market")),
            "{plan:?}"
        );
    }
}
