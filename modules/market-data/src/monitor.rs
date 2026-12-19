//! Work-verification evidence for market collection (Phase 9, ADR 0026): which markets have
//! demand, whether each has a current snapshot and baseline, and how demand compares with holds.
//! Each market counts once however many holders it has. Reads are batched aggregates.

use std::collections::{BTreeMap, HashMap};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    DemandAudit, DemandedMarket, MarketId, MarketInputs, PortError, ReasonCode, RegionId,
    SnapshotState, Stage, StageEvidence, StageEvidenceProvider, TypeId, UnixMillis,
};
use platform_storage::Database;

use crate::MarketError;

pub struct MarketMonitor {
    db: Database,
    /// A snapshot confirmed longer ago than this is outstanding (stale). The assessment rules own
    /// the warn and fail ages; this only decides which markets are not current.
    stale_after: Duration,
}

impl MarketMonitor {
    #[must_use]
    pub fn new(db: Database, orders_refresh: Duration) -> Self {
        Self {
            db,
            stale_after: orders_refresh.saturating_mul(2),
        }
    }
}

/// Subscription id, region, type, demand start, snapshot `observed_at` and `fetched_at`.
type DemandRow = (i64, i64, i64, i64, Option<i64>, Option<i64>);

impl MarketMonitor {
    async fn read_demanded(&self) -> Result<Vec<DemandedMarket>, MarketError> {
        // One row per held market; the holders table is the truth for demand (ADR 0021).
        // One transaction, so the markets and their baselines come from the same state.
        let mut tx = crate::postgres::read::begin_read(&self.db).await?;
        let rows: Vec<DemandRow> = sqlx::query_as(
            "SELECT s.id, s.region_id, s.type_id, MIN(h.created_at), sn.observed_at, sn.fetched_at
             FROM market_data_demand_holders h
             JOIN market_data_subscriptions s ON s.id = h.subscription_id
             LEFT JOIN market_data_snapshots sn ON sn.subscription_id = s.id
             GROUP BY s.id, sn.observed_at, sn.fetched_at ORDER BY s.id",
        )
        .fetch_all(&mut *tx)
        .await
        .map_err(platform_storage::StorageError::from)?;
        let baselines: Vec<(i64, i64, i64)> = sqlx::query_as(
            "SELECT subscription_id, window_days, computed_at FROM market_data_baselines
             WHERE subscription_id IN (SELECT subscription_id FROM market_data_demand_holders)",
        )
        .fetch_all(&mut *tx)
        .await
        .map_err(platform_storage::StorageError::from)?;
        let mut windows: HashMap<i64, BTreeMap<u32, UnixMillis>> = HashMap::new();
        for (id, window, computed_at) in baselines {
            let window = u32::try_from(window).map_err(|_| out_of_range())?;
            windows
                .entry(id)
                .or_default()
                .insert(window, UnixMillis(computed_at));
        }
        rows.into_iter()
            .map(|(id, region, type_id, since, observed, fetched)| {
                Ok(DemandedMarket {
                    market: MarketId {
                        region: RegionId::new(u32::try_from(region).map_err(|_| out_of_range())?),
                        type_id: TypeId::new(u32::try_from(type_id).map_err(|_| out_of_range())?),
                    },
                    demand_since: UnixMillis(since),
                    snapshot: observed.zip(fetched).map(|(o, f)| SnapshotState {
                        observed_at: UnixMillis(o),
                        fetched_at: UnixMillis(f),
                    }),
                    baselines: windows.remove(&id).unwrap_or_default(),
                })
            })
            .collect()
    }

    async fn read_holder_counts(&self, prefix: &str) -> Result<Vec<(MarketId, u64)>, MarketError> {
        let rows: Vec<(i64, i64, i64)> = sqlx::query_as(
            "SELECT s.region_id, s.type_id, COUNT(*)
             FROM market_data_demand_holders h
             JOIN market_data_subscriptions s ON s.id = h.subscription_id
             WHERE starts_with(h.holder, $1)
             GROUP BY s.id ORDER BY s.id",
        )
        .bind(prefix)
        .fetch_all(self.db.pool())
        .await
        .map_err(platform_storage::StorageError::from)?;
        rows.into_iter()
            .map(|(region, type_id, n)| {
                Ok((
                    MarketId {
                        region: RegionId::new(u32::try_from(region).map_err(|_| out_of_range())?),
                        type_id: TypeId::new(u32::try_from(type_id).map_err(|_| out_of_range())?),
                    },
                    u64::try_from(n).map_err(|_| out_of_range())?,
                ))
            })
            .collect()
    }

    async fn evidence(&self, cutoff: UnixMillis) -> Result<StageEvidence, MarketError> {
        let demanded = self.read_demanded().await?;
        Ok(classify(&demanded, cutoff, self.stale_after))
    }
}

fn out_of_range() -> MarketError {
    MarketError::Storage("subscription row out of range".into())
}

/// Partitions demanded markets into current, stale and missing. A market is current when a
/// complete fetch or a `304` confirmed it within `stale_after` of `cutoff` (`fetched_at`, so a
/// valid conditional refresh counts); a partial fetch stores nothing and so never counts.
fn classify(
    demanded: &[DemandedMarket],
    cutoff: UnixMillis,
    stale_after: Duration,
) -> StageEvidence {
    let limit = i64::try_from(stale_after.as_millis()).unwrap_or(i64::MAX);
    let mut current = 0u64;
    let mut outstanding: BTreeMap<ReasonCode, u64> = BTreeMap::new();
    let mut oldest: Option<UnixMillis> = None;
    let mut last_success: Option<UnixMillis> = None;
    for m in demanded {
        let due = match m.snapshot {
            None => Some((ReasonCode::MarketMissing, m.demand_since)),
            Some(s) => {
                last_success = last_success.max(Some(s.fetched_at));
                (cutoff.as_i64().saturating_sub(s.fetched_at.as_i64()) > limit)
                    .then_some((ReasonCode::MarketStale, s.fetched_at))
            }
        };
        match due {
            None => current += 1,
            Some((reason, since)) => {
                *outstanding.entry(reason).or_default() += 1;
                oldest = Some(oldest.map_or(since, |o| o.min(since)));
            }
        }
    }
    StageEvidence {
        crossings: None,
        due_units: BTreeMap::new(),
        observed_at: cutoff,
        expected: demanded.len() as u64,
        current,
        outstanding,
        oldest_due_since: oldest,
        last_success,
        outcomes: BTreeMap::new(),
    }
}

impl MarketInputs for MarketMonitor {
    fn demanded(&self) -> BoxFuture<'_, Result<Vec<DemandedMarket>, PortError>> {
        Box::pin(async move { Ok(self.read_demanded().await?) })
    }
}

impl DemandAudit for MarketMonitor {
    fn holder_counts(
        &self,
        prefix: String,
    ) -> BoxFuture<'_, Result<Vec<(MarketId, u64)>, PortError>> {
        Box::pin(async move { Ok(self.read_holder_counts(&prefix).await?) })
    }
}

impl StageEvidenceProvider for MarketMonitor {
    fn stage(&self) -> Stage {
        Stage::Collection
    }

    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
        Box::pin(async move { Ok(self.evidence(cutoff).await?) })
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::sync::Arc;

    use kernel::{Clock, ManualClock};

    use super::*;
    use crate::catalog::CatalogImporter;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use crate::{MarketReader, MarketSettings, SubscriptionService};

    const FORGE: u32 = 10_000_002;
    const REFRESH: Duration = Duration::from_secs(300);

    fn market(type_id: u32) -> MarketId {
        MarketId {
            region: RegionId::new(FORGE),
            type_id: TypeId::new(type_id),
        }
    }

    struct Rig {
        t: TestDb,
        clock: Arc<ManualClock>,
        service: SubscriptionService,
        monitor: MarketMonitor,
    }

    async fn rig() -> Rig {
        let t = test_db().await;
        let clock = clock();
        CatalogImporter::new(t.db.clone(), FakeSource::new(catalog("R1")), clock.clone())
            .import()
            .await
            .unwrap();
        let service = SubscriptionService::new(
            t.db.clone(),
            clock.clone(),
            MarketSettings {
                orders_interval: REFRESH,
                history_interval: Duration::from_secs(86_400),
            },
        );
        let monitor = MarketMonitor::new(t.db.clone(), REFRESH);
        Rig {
            t,
            clock,
            service,
            monitor,
        }
    }

    impl Rig {
        fn now(&self) -> i64 {
            self.clock.now().as_i64()
        }

        async fn snapshot(&self, id: i64, observed_at: i64, fetched_at: i64) {
            sqlx::query(
                "INSERT INTO market_data_snapshots
                 (subscription_id, observed_at, fetched_at, order_count) VALUES ($1, $2, $3, 1)",
            )
            .bind(id)
            .bind(observed_at)
            .bind(fetched_at)
            .execute(self.t.db.pool())
            .await
            .unwrap();
        }

        async fn baseline(&self, id: i64, window: i64, computed_at: i64) {
            sqlx::query(
                "INSERT INTO market_data_baselines
                 (subscription_id, window_days, average, days_used, total_volume, computed_at)
                 VALUES ($1, $2, 100, 3, 10, $3)",
            )
            .bind(id)
            .bind(window)
            .bind(computed_at)
            .execute(self.t.db.pool())
            .await
            .unwrap();
        }

        async fn evidence(&self) -> StageEvidence {
            self.monitor.collect(self.clock.now()).await.unwrap()
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn demanded_lists_only_markets_with_holders() {
        let r = rig().await;
        assert!(r.monitor.demanded().await.unwrap().is_empty());
        let started = r.now();
        let id = r.service.hold("alert-a", market(34)).await.unwrap().0;
        r.clock.advance(Duration::from_secs(60));
        r.service.hold("alert-b", market(34)).await.unwrap();

        let demanded = r.monitor.demanded().await.unwrap();
        assert_eq!(demanded.len(), 1, "two holders, one shared market");
        assert_eq!(demanded[0].market, market(34));
        assert_eq!(demanded[0].demand_since, UnixMillis(started));
        assert_eq!(demanded[0].snapshot, None);
        assert!(demanded[0].baselines.is_empty());

        r.snapshot(id, started + 1_000, started + 2_000).await;
        r.baseline(id, 7, started + 3_000).await;
        let d = &r.monitor.demanded().await.unwrap()[0];
        let snap = d.snapshot.unwrap();
        assert_eq!(snap.observed_at, UnixMillis(started + 1_000));
        assert_eq!(snap.fetched_at, UnixMillis(started + 2_000));
        assert_eq!(
            d.baselines,
            BTreeMap::from([(7, UnixMillis(started + 3_000))])
        );

        r.service.release("alert-a").await.unwrap();
        r.service.release("alert-b").await.unwrap();
        assert!(r.monitor.demanded().await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn holder_counts_group_by_market_and_prefix() {
        let r = rig().await;
        r.service.hold("market-alerts:a", market(34)).await.unwrap();
        r.service.hold("market-alerts:b", market(34)).await.unwrap();
        r.service.hold("other:c", market(34)).await.unwrap();
        let counts = r
            .monitor
            .holder_counts("market-alerts:".into())
            .await
            .unwrap();
        assert_eq!(counts, vec![(market(34), 2)]);
        assert!(r
            .monitor
            .holder_counts("none:".into())
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_demand_is_expected_zero_not_missing() {
        let r = rig().await;
        let e = r.evidence().await;
        assert_eq!((e.expected, e.current), (0, 0));
        assert!(e.outstanding.is_empty());
        assert_eq!(e.oldest_due_since, None);
        assert_eq!(e.observed_at, r.clock.now());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_shared_market_counts_once_and_a_fresh_snapshot_is_current() {
        let r = rig().await;
        let id = r.service.hold("a", market(34)).await.unwrap().0;
        r.service.hold("b", market(34)).await.unwrap();
        let now = r.now();
        r.snapshot(id, now - 60_000, now - 30_000).await;
        let e = r.evidence().await;
        assert_eq!((e.expected, e.current), (1, 1));
        assert_eq!(e.last_success, Some(UnixMillis(now - 30_000)));
        assert_eq!(e.oldest_due_since, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn missing_snapshot_ages_from_demand_start() {
        let r = rig().await;
        let started = r.now();
        r.service.hold("a", market(34)).await.unwrap();
        r.clock.advance(Duration::from_secs(120));
        let e = r.evidence().await;
        assert_eq!((e.expected, e.current), (1, 0));
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::MarketMissing, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(started)));
        assert_eq!(e.last_success, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_snapshot_past_two_refresh_intervals_is_stale_and_ages_from_last_success() {
        let r = rig().await;
        let id = r.service.hold("a", market(34)).await.unwrap().0;
        let now = r.now();
        r.snapshot(id, now - 700_000, now - 601_000).await;
        let e = r.evidence().await;
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::MarketStale, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(now - 601_000)));

        // Exactly two intervals is still current.
        sqlx::query("UPDATE market_data_snapshots SET fetched_at = $1")
            .bind(now - 600_000)
            .execute(r.t.db.pool())
            .await
            .unwrap();
        assert_eq!(r.evidence().await.current, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_conditional_refresh_keeps_the_market_current() {
        // A 304 moves `fetched_at` only; the old `observed_at` must not make it stale.
        let r = rig().await;
        let id = r.service.hold("a", market(34)).await.unwrap().0;
        let now = r.now();
        r.snapshot(id, now - 3_000_000, now - 100_000).await;
        let e = r.evidence().await;
        assert_eq!((e.expected, e.current), (1, 1));
    }

    /// Adds a demanded market without going through the catalog (only Tritanium is marketable
    /// in the fixture). Returns its subscription id.
    async fn raw_demand(r: &Rig, type_id: i64, holder: &str, since: i64) -> i64 {
        let id: i64 = sqlx::query_scalar(
            "INSERT INTO market_data_subscriptions (region_id, type_id, demand, created_at)
             VALUES ($1, $2, 1, $3) RETURNING id",
        )
        .bind(i64::from(FORGE))
        .bind(type_id)
        .bind(since)
        .fetch_one(r.t.db.pool())
        .await
        .unwrap();
        sqlx::query(
            "INSERT INTO market_data_demand_holders (holder, subscription_id, created_at)
             VALUES ($1, $2, $3)",
        )
        .bind(holder)
        .bind(id)
        .bind(since)
        .execute(r.t.db.pool())
        .await
        .unwrap();
        id
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_stalled_market_is_visible_among_healthy_ones() {
        let r = rig().await;
        let now = r.now();
        let a = r.service.hold("a", market(34)).await.unwrap().0;
        r.snapshot(a, now - 10_000, now - 5_000).await;
        raw_demand(&r, 35, "b", now - 900_000).await;
        let c = raw_demand(&r, 36, "c", now - 5_000_000).await;
        r.snapshot(c, now - 5_000_000, now - 4_000_000).await;

        let e = r.evidence().await;
        assert_eq!((e.expected, e.current), (3, 1));
        assert_eq!(
            e.outstanding,
            BTreeMap::from([(ReasonCode::MarketMissing, 1), (ReasonCode::MarketStale, 1)])
        );
        assert_eq!(e.oldest_due_since, Some(UnixMillis(now - 4_000_000)));
        assert_eq!(e.last_success, Some(UnixMillis(now - 5_000)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reader_reports_the_stored_baseline_revision() {
        let r = rig().await;
        let id = r.service.hold("a", market(34)).await.unwrap().0;
        let reader = MarketReader::new(r.t.db.clone(), r.clock.clone(), Duration::from_secs(900));
        // One complete day of history, so a baseline exists for the window.
        let today = r.now().div_euclid(86_400_000);
        sqlx::query(
            "INSERT INTO market_data_history (subscription_id, day, average, volume, order_count)
             VALUES ($1, $2, 100, 10, 1)",
        )
        .bind(id)
        .bind(today - 1)
        .execute(r.t.db.pool())
        .await
        .unwrap();
        r.baseline(id, 7, 777).await;
        let b = kernel::MarketView::baseline(&reader, market(34), 7)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(b.computed_at, UnixMillis(777));
    }
}
