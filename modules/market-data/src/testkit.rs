//! Shared fakes and a migrated temporary database for unit tests.
#![allow(dead_code)]

use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{ManualClock, PortError, RegionId, TypeId, UnixMillis};
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

use crate::catalog::{
    CatalogData, CatalogRegion, CatalogSource, CatalogStation, CatalogType, ReleaseInfo,
};

pub struct TestDb {
    pub db: Database,
    _dir: TempDir,
}

pub async fn test_db() -> TestDb {
    let dir = tempfile::tempdir().unwrap();
    let db = Database::connect(&StorageConfig {
        path: dir.path().join("test.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    TestDb { db, _dir: dir }
}

pub fn clock() -> Arc<ManualClock> {
    Arc::new(ManualClock::new(UnixMillis(1_000_000)))
}

pub fn catalog(release: &str) -> CatalogData {
    CatalogData {
        release: ReleaseInfo {
            id: release.into(),
            fingerprint: format!("fp-{release}"),
        },
        types: vec![
            CatalogType {
                type_id: TypeId::new(34),
                name: "Tritanium".into(),
                market_group_id: Some(1857),
                published: true,
                volume_micro_m3: Some(10_000),
            },
            CatalogType {
                type_id: TypeId::new(25),
                name: "Corpse Male".into(),
                market_group_id: None,
                published: true,
                volume_micro_m3: None,
            },
            CatalogType {
                type_id: TypeId::new(2),
                name: "Corporation".into(),
                market_group_id: None,
                published: false,
                volume_micro_m3: Some(1),
            },
        ],
        regions: vec![CatalogRegion {
            region_id: RegionId::new(10_000_002),
            name: "The Forge".into(),
        }],
        stations: vec![CatalogStation {
            station_id: 60_003_760,
            name: "Jita - Caldari Navy Assembly Plant".into(),
            region_id: RegionId::new(10_000_002),
        }],
    }
}

/// Serves a fixed catalog and counts fetches.
pub struct FakeSource {
    pub data: Mutex<CatalogData>,
    pub fetches: Mutex<u32>,
}

impl FakeSource {
    pub fn new(data: CatalogData) -> Arc<Self> {
        Arc::new(Self {
            data: Mutex::new(data),
            fetches: Mutex::new(0),
        })
    }
}

impl CatalogSource for FakeSource {
    fn latest_release(&self) -> BoxFuture<'_, Result<ReleaseInfo, PortError>> {
        Box::pin(async { Ok(self.data.lock().unwrap().release.clone()) })
    }

    fn fetch(&self, _release: &ReleaseInfo) -> BoxFuture<'_, Result<CatalogData, PortError>> {
        Box::pin(async {
            *self.fetches.lock().unwrap() += 1;
            Ok(self.data.lock().unwrap().clone())
        })
    }
}
