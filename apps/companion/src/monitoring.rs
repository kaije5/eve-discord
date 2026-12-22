//! Composition of the work-verification evidence providers (Phase 9, ADR 0026). Each module
//! supplies its own stage evidence; this file adds the platform checks that only the composition
//! root can see (PostgreSQL, Redis, gateway, ESI, due work) and gathers one [`Evidence`] set under a
//! shared cutoff. Sampling and storage arrive in job 9.4.

use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use futures_util::future::{join_all, BoxFuture};
use kernel::{
    Dependency, DependencyCheck, ErrorCategory, Evidence, PlatformEvidence,
    PlatformEvidenceProvider, PortError, Stage, StageEvidenceProvider, UnixMillis,
};
use platform_discord::GatewayHealth;
use platform_eve::EsiStats;
use platform_storage::{due, Database};

/// Bounds every provider read. A provider that does not answer is reported as missing evidence,
/// never as healthy.
pub const PROVIDER_TIMEOUT: Duration = Duration::from_secs(2);

type Probe = Arc<dyn Fn() -> Pin<Box<dyn Future<Output = bool> + Send>> + Send + Sync>;

/// Platform dependency and backlog evidence.
pub struct PlatformMonitor {
    db: Database,
    redis: Probe,
    gateway: Arc<GatewayHealth>,
    esi: Arc<EsiStats>,
    timeout: Duration,
    redis_timeout: Duration,
}

impl PlatformMonitor {
    /// `redis` answers whether Redis responds; PostgreSQL is probed through `db`.
    pub fn new<F, Fut>(
        db: Database,
        redis: F,
        gateway: Arc<GatewayHealth>,
        esi: Arc<EsiStats>,
        timeout: Duration,
    ) -> Self
    where
        F: Fn() -> Fut + Send + Sync + 'static,
        Fut: Future<Output = bool> + Send + 'static,
    {
        Self {
            db,
            redis: Arc::new(move || Box::pin(redis())),
            gateway,
            esi,
            timeout,
            redis_timeout: timeout,
        }
    }

    /// Gives the Redis probe its own deadline. It defaults to the shared probe timeout; a test
    /// that needs a hung Redis shortens only this one, so a slow database read under load cannot
    /// be mistaken for the hung probe.
    #[must_use]
    pub fn with_redis_timeout(mut self, redis_timeout: Duration) -> Self {
        self.redis_timeout = redis_timeout;
        self
    }
}

impl PlatformMonitor {
    /// `Some(up)` when the probe answered in time, `None` when it timed out.
    async fn bounded<Fut: Future<Output = bool>>(timeout: Duration, probe: Fut) -> Option<bool> {
        tokio::time::timeout(timeout, probe).await.ok()
    }
}

impl PlatformEvidenceProvider for PlatformMonitor {
    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<PlatformEvidence, PortError>> {
        Box::pin(async move {
            let (database, redis, oldest_due) = tokio::join!(
                Self::bounded(self.timeout, async { self.db.ping().await.is_ok() }),
                Self::bounded(self.redis_timeout, (self.redis)()),
                tokio::time::timeout(self.timeout, due::oldest_due(&self.db, cutoff)),
            );
            // Unreadable due work (query error or timeout) is a platform read failure; the
            // sampler records it as missing evidence rather than as "nothing due".
            let oldest_due = oldest_due
                .map_err(|_| {
                    PortError::new(ErrorCategory::TransientInfra, "due-work read timed out")
                })?
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))?;
            let check = |dependency, available, required| DependencyCheck {
                dependency,
                available,
                required,
            };
            Ok(PlatformEvidence {
                observed_at: cutoff,
                dependencies: vec![
                    check(Dependency::Database, database, true),
                    check(Dependency::Redis, redis, true),
                    // Gateway connectivity, not DM acceptance; a rejected recipient is not an outage.
                    check(Dependency::Gateway, self.gateway.connected(), false),
                ],
                oldest_due_since: oldest_due,
                last_esi_success: self.esi.last_success(),
            })
        })
    }
}

/// Every provider, gathered once per sample.
pub struct Monitoring {
    stages: Vec<Arc<dyn StageEvidenceProvider>>,
    platform: Arc<dyn PlatformEvidenceProvider>,
    timeout: Duration,
}

impl Monitoring {
    #[must_use]
    pub fn new(
        stages: Vec<Arc<dyn StageEvidenceProvider>>,
        platform: Arc<dyn PlatformEvidenceProvider>,
        timeout: Duration,
    ) -> Self {
        Self {
            stages,
            platform,
            timeout,
        }
    }

    /// Reads every provider at the shared `cutoff`. A failed or slow provider leaves its slot
    /// empty; the assessment then reports `unknown` for it. No provider sends anything.
    pub async fn sample(&self, cutoff: UnixMillis) -> Evidence {
        let timeout = self.timeout;
        let stages = join_all(self.stages.iter().map(|p| async move {
            let result = tokio::time::timeout(timeout, p.collect(cutoff)).await;
            (p.stage(), settle(p.stage().name(), result))
        }));
        let platform = async {
            let result = tokio::time::timeout(timeout, self.platform.collect(cutoff)).await;
            settle("platform", result)
        };
        let (stages, platform) = tokio::join!(stages, platform);
        let mut evidence = Evidence {
            collection: None,
            evaluation: None,
            delivery: None,
            platform,
        };
        for (stage, e) in stages {
            match stage {
                Stage::Collection => evidence.collection = e,
                Stage::Evaluation => evidence.evaluation = e,
                Stage::Delivery => evidence.delivery = e,
            }
        }
        evidence
    }
}

/// Logs a failed read by stage name only (no error text from adapters) and drops it.
fn settle<T>(
    name: &'static str,
    result: Result<Result<T, PortError>, tokio::time::error::Elapsed>,
) -> Option<T> {
    match result {
        Ok(Ok(value)) => Some(value),
        Ok(Err(error)) => {
            tracing::warn!(stage = name, category = ?error.category, "monitoring evidence unavailable");
            None
        }
        Err(_) => {
            tracing::warn!(stage = name, "monitoring evidence timed out");
            None
        }
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::sync::atomic::{AtomicU32, Ordering};

    use kernel::{ReasonCode, StageEvidence, Status, Thresholds};
    use platform_storage::testing::TestDb;

    use super::*;

    const NOW: i64 = 1_800_000_000_000;
    /// Probe and provider deadline for tests. Generous on purpose: the real-database tests must
    /// not race a loaded machine, and the tests that need a deadline to expire use a paused clock.
    const T: Duration = Duration::from_secs(30);

    type Db = TestDb;

    async fn db() -> Db {
        TestDb::migrated().await
    }

    fn monitor(
        db: &Db,
        redis_up: bool,
        gateway: Arc<GatewayHealth>,
        esi: Arc<EsiStats>,
    ) -> PlatformMonitor {
        PlatformMonitor::new(
            db.db.clone(),
            move || async move { redis_up },
            gateway,
            esi,
            T,
        )
    }

    fn connected() -> Arc<GatewayHealth> {
        let g = Arc::new(GatewayHealth::new());
        g.observe(0, serenity_stage_connected());
        g
    }

    fn serenity_stage_connected() -> platform_discord::ConnectionStage {
        platform_discord::ConnectionStage::Connected
    }

    fn check(e: &PlatformEvidence, d: Dependency) -> DependencyCheck {
        e.dependencies
            .iter()
            .find(|c| c.dependency == d)
            .unwrap()
            .clone()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn healthy_platform_reports_every_dependency_available() {
        let d = db().await;
        let m = monitor(&d, true, connected(), Arc::new(EsiStats::default()));
        let e = m.collect(UnixMillis(NOW)).await.unwrap();
        assert_eq!(e.observed_at, UnixMillis(NOW));
        for dep in [Dependency::Database, Dependency::Redis, Dependency::Gateway] {
            assert_eq!(check(&e, dep).available, Some(true), "{dep:?}");
        }
        assert!(check(&e, Dependency::Database).required);
        assert!(check(&e, Dependency::Redis).required);
        assert!(!check(&e, Dependency::Gateway).required);
        assert_eq!(e.oldest_due_since, None);
        assert_eq!(e.last_esi_success, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn lost_redis_is_unavailable_and_a_gateway_disconnect_is_visible() {
        let d = db().await;
        let g = connected();
        g.observe(0, platform_discord::ConnectionStage::Disconnected);
        let m = monitor(&d, false, g, Arc::new(EsiStats::default()));
        let e = m.collect(UnixMillis(NOW)).await.unwrap();
        assert_eq!(check(&e, Dependency::Redis).available, Some(false));
        assert_eq!(check(&e, Dependency::Gateway).available, Some(false));
        assert_eq!(check(&e, Dependency::Database).available, Some(true));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_gateway_that_never_reported_is_unknown_not_down() {
        let d = db().await;
        let m = monitor(
            &d,
            true,
            Arc::new(GatewayHealth::new()),
            Arc::new(EsiStats::default()),
        );
        let e = m.collect(UnixMillis(NOW)).await.unwrap();
        assert_eq!(check(&e, Dependency::Gateway).available, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_hung_redis_probe_is_unknown_after_the_timeout() {
        let d = db().await;
        // Open the first connection now: the probe deadline must expire on Redis, not on the
        // cost of connecting a cold pool.
        d.db.ping().await.unwrap();
        let m = PlatformMonitor::new(
            d.db.clone(),
            std::future::pending::<bool>,
            connected(),
            Arc::new(EsiStats::default()),
            // The database probes get a deadline no loaded machine misses; only the hung Redis
            // probe is cut short, so the test does not race the database against the clock.
            Duration::from_secs(30),
        )
        .with_redis_timeout(Duration::from_millis(50));
        let e = m.collect(UnixMillis(NOW)).await.unwrap();
        assert_eq!(check(&e, Dependency::Redis).available, None);
        assert_eq!(check(&e, Dependency::Database).available, Some(true));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn due_work_is_reported_from_its_due_time() {
        let d = db().await;
        sqlx::query(
            "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status,
                                 available_at, created_at)
             VALUES ('e1', 'Evt', 'jobs:maintenance', '{}', 'k', 'pending', $1, $1)",
        )
        .bind(NOW - 900_000)
        .execute(d.db.pool())
        .await
        .unwrap();
        let m = monitor(&d, true, connected(), Arc::new(EsiStats::default()));
        let e = m.collect(UnixMillis(NOW)).await.unwrap();
        assert_eq!(e.oldest_due_since, Some(UnixMillis(NOW - 900_000)));
    }

    // ---- aggregation ----

    struct Fixed(Stage, Result<StageEvidence, PortError>, Arc<AtomicU32>);

    impl StageEvidenceProvider for Fixed {
        fn stage(&self) -> Stage {
            self.0
        }
        fn collect(&self, _: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
            self.2.fetch_add(1, Ordering::SeqCst);
            let r = self.1.clone();
            Box::pin(async move { r })
        }
    }

    struct Hung(Stage);

    impl StageEvidenceProvider for Hung {
        fn stage(&self) -> Stage {
            self.0
        }
        fn collect(&self, _: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
            Box::pin(std::future::pending())
        }
    }

    struct FixedPlatform(PlatformEvidence);

    impl PlatformEvidenceProvider for FixedPlatform {
        fn collect(&self, _: UnixMillis) -> BoxFuture<'_, Result<PlatformEvidence, PortError>> {
            let e = self.0.clone();
            Box::pin(async move { Ok(e) })
        }
    }

    fn stage_ok(n: u64) -> StageEvidence {
        StageEvidence {
            crossings: None,
            due_units: BTreeMap::new(),
            observed_at: UnixMillis(NOW),
            expected: n,
            current: n,
            outstanding: BTreeMap::new(),
            oldest_due_since: None,
            last_success: None,
            outcomes: BTreeMap::new(),
        }
    }

    fn platform_ok() -> PlatformEvidence {
        PlatformEvidence {
            observed_at: UnixMillis(NOW),
            dependencies: vec![DependencyCheck {
                dependency: Dependency::Database,
                available: Some(true),
                required: true,
            }],
            oldest_due_since: None,
            last_esi_success: None,
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_real_providers_agree_that_an_empty_system_is_idle() {
        let d = db().await;
        let market = Arc::new(market_data::MarketMonitor::new(
            d.db.clone(),
            Duration::from_secs(300),
        ));
        let m = Monitoring::new(
            vec![
                market.clone(),
                Arc::new(market_alerts::EvaluationMonitor::new(
                    d.db.clone(),
                    market.clone(),
                    market,
                    Duration::from_secs(900),
                    UnixMillis(NOW),
                )),
                Arc::new(market_alerts::DeliveryMonitor::new(d.db.clone())),
            ],
            Arc::new(monitor(
                &d,
                true,
                connected(),
                Arc::new(EsiStats::default()),
            )),
            T,
        );
        let e = m.sample(UnixMillis(NOW)).await;
        assert!(e.collection.is_some() && e.evaluation.is_some() && e.delivery.is_some());
        let a = kernel::assess(
            UnixMillis(NOW),
            &e,
            &Thresholds::new(Duration::from_secs(300), Duration::from_secs(900)),
        );
        assert_eq!(a.status, Status::Idle, "{a:?}");
    }

    #[tokio::test(start_paused = true)]
    async fn a_failed_or_hung_provider_leaves_only_its_slot_empty() {
        let calls = Arc::new(AtomicU32::new(0));
        let m = Monitoring::new(
            vec![
                Arc::new(Fixed(Stage::Collection, Ok(stage_ok(2)), calls.clone())),
                Arc::new(Fixed(
                    Stage::Evaluation,
                    Err(PortError::new(ErrorCategory::TransientInfra, "db down")),
                    calls.clone(),
                )),
                Arc::new(Hung(Stage::Delivery)),
            ],
            Arc::new(FixedPlatform(platform_ok())),
            T,
        );
        let e = m.sample(UnixMillis(NOW)).await;
        assert_eq!(e.collection, Some(stage_ok(2)));
        assert_eq!(e.evaluation, None);
        assert_eq!(e.delivery, None);
        assert!(e.platform.is_some());
        assert_eq!(
            calls.load(Ordering::SeqCst),
            2,
            "each provider is read once"
        );

        // The assessment never calls a missing stage healthy.
        let a = kernel::assess(
            UnixMillis(NOW),
            &e,
            &Thresholds::new(Duration::from_secs(300), Duration::from_secs(900)),
        );
        assert_eq!(a.status, Status::Unknown);
        assert!(a.reasons.contains(&ReasonCode::EvidenceMissing));
    }
}
