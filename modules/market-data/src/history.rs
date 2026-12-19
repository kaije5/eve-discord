//! `FetchMarketHistory`: fetch the daily history of one market, store it and recompute the
//! baselines. The baselines are replaced together with the day rows in one transaction.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{Clock, Job, JobContext, JobEnvelope, MarketBaselineUpdated, MarketId, UnixMillis};
use platform_eve::{EsiClient, EsiError, HistoryResult};
use platform_storage::{outbox, schedule, Database};

use crate::domain::{baseline, UnixDay};
use crate::jobs::FetchMarketHistory;
use crate::postgres::collect;
use crate::postgres::history::{self, HistoryRow};
use crate::subscriptions::history_key;
use crate::MarketError;

/// What a source returns for one market's history.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum HistoryOutcome {
    Fresh {
        days: Vec<HistoryRow>,
        etag: Option<String>,
        expires: Option<UnixMillis>,
    },
    NotModified {
        expires: Option<UnixMillis>,
    },
}

/// Where history comes from: ESI in production, a fake in tests.
pub trait HistorySource: Send + Sync {
    fn history(
        &self,
        market: MarketId,
        if_none_match: Option<String>,
    ) -> BoxFuture<'_, Result<HistoryOutcome, EsiError>>;
}

/// The ESI adapter.
pub struct EsiHistorySource(pub Arc<EsiClient>);

impl HistorySource for EsiHistorySource {
    fn history(
        &self,
        market: MarketId,
        if_none_match: Option<String>,
    ) -> BoxFuture<'_, Result<HistoryOutcome, EsiError>> {
        Box::pin(async move {
            let result = self
                .0
                .market_history(market.region, market.type_id, if_none_match.as_deref())
                .await?;
            Ok(match result {
                HistoryResult::NotModified { expires } => HistoryOutcome::NotModified { expires },
                HistoryResult::Fresh {
                    days,
                    etag,
                    expires,
                    ..
                } => HistoryOutcome::Fresh {
                    days: days
                        .into_iter()
                        .map(|d| HistoryRow {
                            day: UnixDay(d.epoch_day),
                            average: d.average,
                            volume: d.volume,
                            order_count: d.order_count,
                        })
                        .collect(),
                    etag,
                    expires,
                },
            })
        })
    }
}

/// What one run did.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HistoryCollectOutcome {
    /// No demand, a missing subscription, or the cache window has not passed: nothing was sent.
    Skipped,
    NotModified,
    Stored,
}

pub struct HistoryCollector {
    db: Database,
    clock: Arc<dyn Clock>,
    source: Arc<dyn HistorySource>,
    periods_days: Vec<u32>,
    publish_events: bool,
}

fn esi_error(error: EsiError) -> MarketError {
    MarketError::Upstream {
        category: error.category(),
        message: error.to_string(),
        retry_after: error.retry_after(),
    }
}

impl HistoryCollector {
    /// `periods_days` are the baseline windows to keep (`MarketSection::supported_periods_days`).
    /// `publish_events` writes a `MarketBaselineUpdated` outbox row, at most one per UTC day; keep
    /// it off until a module consumes `jobs:alerts:evaluate`.
    #[must_use]
    pub fn new(
        db: Database,
        clock: Arc<dyn Clock>,
        source: Arc<dyn HistorySource>,
        periods_days: Vec<u32>,
        publish_events: bool,
    ) -> Self {
        Self {
            db,
            clock,
            source,
            periods_days,
            publish_events,
        }
    }

    pub async fn collect(
        &self,
        job: &FetchMarketHistory,
        ctx: &JobContext,
    ) -> Result<HistoryCollectOutcome, MarketError> {
        let market = job.market();
        let (etag, expires_at) = {
            let mut conn = self.db.pool().acquire().await?;
            let Some((stored, demand)) =
                collect::subscription(&mut conn, job.subscription_id).await?
            else {
                return Ok(HistoryCollectOutcome::Skipped);
            };
            if stored != market || demand == 0 {
                return Ok(HistoryCollectOutcome::Skipped);
            }
            (
                history::etag(&mut conn, job.subscription_id).await?,
                history::expires_at(&mut conn, job.subscription_id).await?,
            )
        };
        if expires_at.is_some_and(|expires| self.clock.now().as_i64() < expires) {
            return Ok(HistoryCollectOutcome::Skipped);
        }
        let outcome = self.source.history(market, etag).await.map_err(esi_error)?;
        let now = self.clock.now();
        let key = history_key(market);
        match outcome {
            HistoryOutcome::NotModified { expires } => {
                let mut tx = self.db.begin().await?;
                collect::lock_subscription(&mut tx, job.subscription_id).await?;
                history::put_state(&mut tx, job.subscription_id, None, expires, now).await?;
                follow_expiry(&mut tx, &key, expires, now).await?;
                // The data is unchanged but the window moved with the calendar.
                let (today, baselines) = self.recompute(&mut tx, job.subscription_id, now).await?;
                if !baselines.is_empty() {
                    self.publish(&mut tx, job, ctx, today, now).await?;
                }
                tx.commit()
                    .await
                    .map_err(platform_storage::StorageError::from)?;
                Ok(HistoryCollectOutcome::NotModified)
            }
            HistoryOutcome::Fresh {
                days,
                etag,
                expires,
            } => {
                let mut tx = self.db.begin().await?;
                collect::lock_subscription(&mut tx, job.subscription_id).await?;
                history::upsert_days(&mut tx, job.subscription_id, &days).await?;
                let (today, baselines) = self.recompute(&mut tx, job.subscription_id, now).await?;
                history::put_state(&mut tx, job.subscription_id, etag.as_deref(), expires, now)
                    .await?;
                follow_expiry(&mut tx, &key, expires, now).await?;
                if !baselines.is_empty() {
                    self.publish(&mut tx, job, ctx, today, now).await?;
                }
                tx.commit()
                    .await
                    .map_err(platform_storage::StorageError::from)?;
                Ok(HistoryCollectOutcome::Stored)
            }
        }
    }
}

impl HistoryCollector {
    /// Replaces the stored baselines with ones computed from the stored days for `now`'s UTC day.
    async fn recompute(
        &self,
        conn: &mut platform_storage::Connection,
        id: i64,
        now: UnixMillis,
    ) -> Result<(UnixDay, Vec<kernel::BaselineView>), MarketError> {
        let today = UnixDay::containing(now);
        let longest = self.periods_days.iter().copied().max().unwrap_or(0);
        let stored = history::days_from(conn, id, i64::from(today.0) - i64::from(longest)).await?;
        let baselines: Vec<_> = self
            .periods_days
            .iter()
            .filter_map(|&window| baseline(&stored, today, window))
            .collect();
        history::replace_baselines(conn, id, &baselines, now).await?;
        Ok((today, baselines))
    }

    /// At most one event per subscription and UTC day: the outbox key repeats within a day.
    async fn publish(
        &self,
        conn: &mut platform_storage::Connection,
        job: &FetchMarketHistory,
        ctx: &JobContext,
        today: UnixDay,
        now: UnixMillis,
    ) -> Result<(), MarketError> {
        if !self.publish_events {
            return Ok(());
        }
        let event = MarketBaselineUpdated {
            region_id: job.region_id,
            type_id: job.type_id,
            utc_day: today.0,
        };
        let idem = format!("baseline:{}:{}", job.subscription_id, today.0);
        let envelope = JobEnvelope::new(&event, idem, ctx.correlation_id, now, now)
            .map_err(|e| MarketError::Storage(e.to_string()))?;
        outbox::enqueue(
            conn,
            <MarketBaselineUpdated as Job>::JOB_TYPE,
            <MarketBaselineUpdated as Job>::QUEUE,
            &envelope,
            now,
        )
        .await?;
        Ok(())
    }
}

/// The scheduler already moved `next_run_at` by one interval; ESI says when the data changes, so
/// align the next run with `Expires` when that is later than now.
async fn follow_expiry(
    conn: &mut platform_storage::Connection,
    key: &str,
    expires: Option<UnixMillis>,
    now: UnixMillis,
) -> Result<(), MarketError> {
    if let Some(expires) = expires.filter(|e| e.as_i64() > now.as_i64()) {
        schedule::advance(conn, key, expires).await?;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::catalog::CatalogImporter;
    use crate::testkit::{catalog, clock, test_db, FakeSource, TestDb};
    use crate::{MarketSettings, SubscriptionService};
    use kernel::{ErrorCategory, Isk, ManualClock, RegionId, TypeId};
    use std::collections::VecDeque;
    use std::sync::Mutex;
    use std::time::Duration;
    use tokio_util::sync::CancellationToken;
    use uuid::Uuid;

    const DAY_MS: i64 = 86_400_000;

    #[derive(Default)]
    struct Script {
        replies: Mutex<VecDeque<Result<HistoryOutcome, EsiError>>>,
        calls: Mutex<Vec<Option<String>>>,
    }

    impl HistorySource for Script {
        fn history(
            &self,
            _market: MarketId,
            if_none_match: Option<String>,
        ) -> BoxFuture<'_, Result<HistoryOutcome, EsiError>> {
            Box::pin(async move {
                self.calls.lock().unwrap().push(if_none_match);
                self.replies
                    .lock()
                    .unwrap()
                    .pop_front()
                    .unwrap_or(Err(EsiError::Transport))
            })
        }
    }

    fn market() -> MarketId {
        MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(34),
        }
    }

    fn row(day: i32, average: i64, volume: u64) -> HistoryRow {
        HistoryRow {
            day: UnixDay(day),
            average: Isk::from_hundredths(average),
            volume,
            order_count: 1,
        }
    }

    fn fresh(days: Vec<HistoryRow>, expires: Option<i64>) -> Result<HistoryOutcome, EsiError> {
        Ok(HistoryOutcome::Fresh {
            days,
            etag: Some("\"h1\"".into()),
            expires: expires.map(UnixMillis),
        })
    }

    fn ctx(clock: Arc<ManualClock>) -> JobContext {
        JobContext {
            job_id: Uuid::new_v4(),
            correlation_id: Uuid::new_v4(),
            attempt: 0,
            idempotency_key: "k".into(),
            clock,
            cancel: CancellationToken::new(),
        }
    }

    struct Rig {
        t: TestDb,
        clock: Arc<ManualClock>,
        script: Arc<Script>,
        collector: HistoryCollector,
        job: FetchMarketHistory,
    }

    /// Starts on UTC day 100 plus a little, so history days 1..=99 are complete.
    async fn rig() -> Rig {
        let t = test_db().await;
        let clock = clock();
        clock.advance(Duration::from_millis(u64::try_from(100 * DAY_MS).unwrap()));
        CatalogImporter::new(t.db.clone(), FakeSource::new(catalog("R1")), clock.clone())
            .import()
            .await
            .unwrap();
        let service = SubscriptionService::new(
            t.db.clone(),
            clock.clone(),
            MarketSettings {
                orders_interval: Duration::from_secs(300),
                history_interval: Duration::from_secs(86_400),
            },
        );
        let id = service.hold("test", market()).await.unwrap();
        let script = Arc::new(Script::default());
        let collector = HistoryCollector::new(
            t.db.clone(),
            clock.clone(),
            script.clone(),
            vec![7, 30],
            true,
        );
        Rig {
            t,
            clock,
            script,
            collector,
            job: FetchMarketHistory::new(id.0, market()),
        }
    }

    impl Rig {
        fn reply(&self, reply: Result<HistoryOutcome, EsiError>) {
            self.script.replies.lock().unwrap().push_back(reply);
        }

        async fn run(&self) -> Result<HistoryCollectOutcome, MarketError> {
            self.collector
                .collect(&self.job, &ctx(self.clock.clone()))
                .await
        }

        async fn count(&self, sql: &'static str) -> i64 {
            sqlx::query_scalar(sql)
                .fetch_one(self.t.db.pool())
                .await
                .unwrap()
        }

        async fn baseline(&self, window: i64) -> Option<(i64, i64)> {
            sqlx::query_as(
                "SELECT average, days_used FROM market_data_baselines WHERE window_days = $1",
            )
            .bind(window)
            .fetch_optional(self.t.db.pool())
            .await
            .unwrap()
        }
    }

    const OUTBOX: &str = "SELECT COUNT(*) FROM outbox";

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn upserts_days_and_computes_baseline_per_period() {
        let r = rig().await;
        // Day 99 and 98: average 100.00 / 200.00 with equal volume gives 150.00.
        r.reply(fresh(vec![row(98, 20_000, 10), row(99, 10_000, 10)], None));
        assert_eq!(r.run().await.unwrap(), HistoryCollectOutcome::Stored);
        assert_eq!(r.count("SELECT COUNT(*) FROM market_data_history").await, 2);
        assert_eq!(r.baseline(7).await, Some((15_000, 2)));
        assert_eq!(r.baseline(30).await, Some((15_000, 2)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn periods_only_cover_their_window() {
        let r = rig().await;
        r.reply(fresh(vec![row(90, 40_000, 10), row(99, 10_000, 10)], None));
        r.run().await.unwrap();
        assert_eq!(r.baseline(7).await, Some((10_000, 1)));
        assert_eq!(r.baseline(30).await, Some((25_000, 2)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn refetch_is_idempotent() {
        let r = rig().await;
        let days = vec![row(98, 20_000, 10), row(99, 10_000, 10)];
        r.reply(fresh(days.clone(), Some(100 * DAY_MS + 1_000)));
        r.run().await.unwrap();
        r.clock.advance(Duration::from_secs(2));
        r.reply(fresh(days, None));
        r.run().await.unwrap();
        assert_eq!(r.count("SELECT COUNT(*) FROM market_data_history").await, 2);
        assert_eq!(
            r.count("SELECT COUNT(*) FROM market_data_baselines").await,
            2
        );
        assert_eq!(r.baseline(7).await, Some((15_000, 2)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn gap_days_are_skipped() {
        let r = rig().await;
        r.reply(fresh(vec![row(93, 10_000, 10), row(99, 20_000, 10)], None));
        r.run().await.unwrap();
        assert_eq!(r.baseline(7).await, Some((15_000, 2)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn baseline_uses_complete_days_only() {
        let r = rig().await;
        // Day 100 is today: excluded.
        r.reply(fresh(
            vec![row(99, 10_000, 10), row(100, 90_000, 1_000)],
            None,
        ));
        r.run().await.unwrap();
        assert_eq!(r.baseline(7).await, Some((10_000, 1)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn no_history_deletes_stale_baseline() {
        let r = rig().await;
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(100 * DAY_MS + 1_000)));
        r.run().await.unwrap();
        assert!(r.baseline(7).await.is_some());
        // A month later every stored day has left the 7 day window.
        r.clock.advance(Duration::from_secs(10 * 86_400));
        r.reply(fresh(vec![], None));
        r.run().await.unwrap();
        assert_eq!(r.baseline(7).await, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn not_modified_emits_nothing() {
        let r = rig().await;
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(100 * DAY_MS + 1_000)));
        r.run().await.unwrap();
        let events = r.count(OUTBOX).await;
        r.clock.advance(Duration::from_secs(2));
        r.reply(Ok(HistoryOutcome::NotModified {
            expires: Some(UnixMillis(100 * DAY_MS + 50_000)),
        }));
        assert_eq!(r.run().await.unwrap(), HistoryCollectOutcome::NotModified);
        assert_eq!(r.script.calls.lock().unwrap()[1].as_deref(), Some("\"h1\""));
        assert_eq!(r.count(OUTBOX).await, events);
        assert_eq!(
            r.count("SELECT expires_at FROM market_data_history_state")
                .await,
            100 * DAY_MS + 50_000
        );
        assert_eq!(r.baseline(7).await, Some((10_000, 1)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn failed_fetch_keeps_old_baseline() {
        let r = rig().await;
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(100 * DAY_MS + 1_000)));
        r.run().await.unwrap();
        r.clock.advance(Duration::from_secs(2));
        r.reply(Err(EsiError::Server(502)));
        let err = r.run().await.unwrap_err();
        assert_eq!(err.category(), ErrorCategory::TransientInfra);
        assert_eq!(r.baseline(7).await, Some((10_000, 1)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn emits_one_event_per_utc_day() {
        let r = rig().await;
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(100 * DAY_MS + 1_000)));
        r.run().await.unwrap();
        r.clock.advance(Duration::from_secs(2));
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(100 * DAY_MS + 5_000)));
        r.run().await.unwrap();
        assert_eq!(r.count(OUTBOX).await, 1);
        r.clock.advance(Duration::from_secs(86_400));
        r.reply(fresh(vec![row(99, 10_000, 10), row(100, 12_000, 5)], None));
        r.run().await.unwrap();
        assert_eq!(r.count(OUTBOX).await, 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn early_fire_and_released_subscription_send_no_request() {
        let r = rig().await;
        r.reply(fresh(
            vec![row(99, 10_000, 10)],
            Some(100 * DAY_MS + 3_600_000),
        ));
        r.run().await.unwrap();
        assert_eq!(r.run().await.unwrap(), HistoryCollectOutcome::Skipped);
        assert_eq!(r.script.calls.lock().unwrap().len(), 1);
        sqlx::query("UPDATE market_data_subscriptions SET demand = 0")
            .execute(r.t.db.pool())
            .await
            .unwrap();
        r.clock.advance(Duration::from_secs(86_400));
        assert_eq!(r.run().await.unwrap(), HistoryCollectOutcome::Skipped);
        assert_eq!(r.script.calls.lock().unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn expiry_moves_the_schedule_next_run() {
        let r = rig().await;
        let at = 100 * DAY_MS + 3_600_000;
        r.reply(fresh(vec![row(99, 10_000, 10)], Some(at)));
        r.run().await.unwrap();
        assert_eq!(
            r.count(
                "SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'market-history:10000002:34'"
            )
            .await,
            at
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn not_modified_on_a_later_day_drops_expired_days() {
        let r = rig().await;
        r.reply(fresh(
            vec![row(93, 10_000, 10), row(99, 20_000, 10)],
            Some(100 * DAY_MS + 1_000),
        ));
        r.run().await.unwrap();
        assert_eq!(r.baseline(7).await, Some((15_000, 2)));
        // Two days later day 93 is outside the 7 day window; ESI still answers 304.
        r.clock.advance(Duration::from_secs(2 * 86_400));
        r.reply(Ok(HistoryOutcome::NotModified { expires: None }));
        assert_eq!(r.run().await.unwrap(), HistoryCollectOutcome::NotModified);
        assert_eq!(r.baseline(7).await, Some((20_000, 1)));
        assert_eq!(r.count(OUTBOX).await, 2);
    }
}
