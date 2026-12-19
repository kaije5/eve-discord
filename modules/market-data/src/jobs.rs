//! Job payloads and the module's registration with the job system.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    register, Job, JobRegistrar, MarketId, Module, Queue, RegionId, TypeId, WorkerOptions,
};
use serde::{Deserialize, Serialize};

use crate::catalog::CatalogImporter;
use crate::history::HistoryCollector;
use crate::orders::OrdersCollector;
use crate::MarketError;

/// Refreshes the SDE catalog when a new release exists.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SyncStaticData {}

impl Job for SyncStaticData {
    const JOB_TYPE: &'static str = "SyncStaticData";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::StaticData;
}

macro_rules! market_job {
    ($(#[$m:meta])* $name:ident, $job_type:literal, $queue:expr) => {
        $(#[$m])*
        #[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
        pub struct $name {
            pub subscription_id: i64,
            pub region_id: u32,
            pub type_id: u32,
        }

        impl $name {
            #[must_use]
            pub fn new(subscription_id: i64, market: MarketId) -> Self {
                Self {
                    subscription_id,
                    region_id: market.region.get(),
                    type_id: market.type_id.get(),
                }
            }

            #[must_use]
            pub fn market(&self) -> MarketId {
                MarketId {
                    region: RegionId::new(self.region_id),
                    type_id: TypeId::new(self.type_id),
                }
            }
        }

        impl Job for $name {
            const JOB_TYPE: &'static str = $job_type;
            const SCHEMA_VERSION: u16 = 1;
            const QUEUE: Queue = $queue;
        }
    };
}

market_job!(
    /// Fetches the order book of one market and stores a snapshot.
    FetchMarketOrders,
    "FetchMarketOrders",
    Queue::MarketOrders
);
market_job!(
    /// Fetches daily history of one market and recomputes its baselines.
    FetchMarketHistory,
    "FetchMarketHistory",
    Queue::MarketHistory
);

/// The market data module: catalog, subscriptions and collection jobs.
pub struct MarketDataModule {
    importer: Arc<CatalogImporter>,
    orders: Option<Arc<OrdersCollector>>,
    history: Option<Arc<HistoryCollector>>,
}

impl MarketDataModule {
    #[must_use]
    pub fn new(importer: Arc<CatalogImporter>) -> Self {
        Self {
            importer,
            orders: None,
            history: None,
        }
    }

    /// Adds the `FetchMarketHistory` handler.
    #[must_use]
    pub fn with_history(mut self, collector: Arc<HistoryCollector>) -> Self {
        self.history = Some(collector);
        self
    }

    /// Adds the `FetchMarketOrders` handler.
    #[must_use]
    pub fn with_orders(mut self, collector: Arc<OrdersCollector>) -> Self {
        self.orders = Some(collector);
        self
    }
}

impl Module for MarketDataModule {
    fn name(&self) -> &'static str {
        "market-data"
    }

    fn register_jobs(&self, registrar: &mut dyn JobRegistrar) {
        let importer = Arc::clone(&self.importer);
        register::<SyncStaticData, _, _>(
            registrar,
            WorkerOptions {
                timeout: Some(Duration::from_secs(300)),
                max_attempts: None,
                concurrency: 1,
            },
            move |_ctx, _job| {
                let importer = Arc::clone(&importer);
                async move {
                    importer
                        .import()
                        .await
                        .map(|_| ())
                        .map_err(MarketError::into_job_error)
                }
            },
        );
        if let Some(collector) = &self.orders {
            let collector = Arc::clone(collector);
            register::<FetchMarketOrders, _, _>(
                registrar,
                WorkerOptions {
                    timeout: Some(Duration::from_secs(120)),
                    max_attempts: None,
                    concurrency: 4,
                },
                move |ctx, job| {
                    let collector = Arc::clone(&collector);
                    async move {
                        collector
                            .collect(&job, &ctx)
                            .await
                            .map(|_| ())
                            .map_err(MarketError::into_job_error)
                    }
                },
            );
        }
        if let Some(collector) = &self.history {
            let collector = Arc::clone(collector);
            register::<FetchMarketHistory, _, _>(
                registrar,
                WorkerOptions {
                    timeout: Some(Duration::from_secs(60)),
                    max_attempts: None,
                    concurrency: 2,
                },
                move |ctx, job| {
                    let collector = Arc::clone(&collector);
                    async move {
                        collector
                            .collect(&job, &ctx)
                            .await
                            .map(|_| ())
                            .map_err(MarketError::into_job_error)
                    }
                },
            );
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::{catalog, clock, test_db, FakeSource};
    use kernel::BoxedJobRegistration;

    #[derive(Default)]
    struct Collect(Vec<BoxedJobRegistration>);
    impl JobRegistrar for Collect {
        fn register_boxed(&mut self, registration: BoxedJobRegistration) {
            self.0.push(registration);
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn sync_job_is_registered_with_static_data_queue() {
        let t = test_db().await;
        let importer = Arc::new(CatalogImporter::new(
            t.db.clone(),
            FakeSource::new(catalog("R1")),
            clock(),
        ));
        let module = MarketDataModule::new(importer);
        assert_eq!(module.name(), "market-data");
        let mut collect = Collect::default();
        module.register_jobs(&mut collect);
        assert_eq!(collect.0.len(), 1);
        let reg = &collect.0[0];
        assert_eq!(reg.job_type, "SyncStaticData");
        assert_eq!(reg.queue, Queue::StaticData);
        assert_eq!(reg.options.concurrency, 1);
    }
}
