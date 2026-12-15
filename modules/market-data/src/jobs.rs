//! Job payloads and the module's registration with the job system.

use std::sync::Arc;
use std::time::Duration;

use kernel::{register, Job, JobError, JobRegistrar, Module, Queue, WorkerOptions};
use serde::{Deserialize, Serialize};

use crate::catalog::CatalogImporter;

/// Refreshes the SDE catalog when a new release exists.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SyncStaticData {}

impl Job for SyncStaticData {
    const JOB_TYPE: &'static str = "SyncStaticData";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::StaticData;
}

/// The market data module: catalog, subscriptions and collection jobs.
pub struct MarketDataModule {
    importer: Arc<CatalogImporter>,
}

impl MarketDataModule {
    #[must_use]
    pub fn new(importer: Arc<CatalogImporter>) -> Self {
        Self { importer }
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
                        .map_err(|e| JobError::new(e.category(), e.to_string()))
                }
            },
        );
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
