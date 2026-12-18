use futures_util::future::BoxFuture;
use kernel::{Clock, PortError, RegionId, TypeId};
use platform_storage::Database;
use std::sync::Arc;

use crate::sqlite::catalog as store;
use crate::MarketError;

/// Identifies a published SDE release. `fingerprint` changes only when table data changes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReleaseInfo {
    pub id: String,
    pub fingerprint: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CatalogType {
    pub type_id: TypeId,
    pub name: String,
    pub market_group_id: Option<u32>,
    pub published: bool,
    /// Unpackaged volume in micro cubic metres; `None` when the SDE has none.
    pub volume_micro_m3: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CatalogRegion {
    pub region_id: RegionId,
    pub name: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CatalogStation {
    pub station_id: u64,
    pub name: String,
    pub region_id: RegionId,
}

/// Everything one import writes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CatalogData {
    pub release: ReleaseInfo,
    pub types: Vec<CatalogType>,
    pub regions: Vec<CatalogRegion>,
    pub stations: Vec<CatalogStation>,
}

/// Where the catalog comes from. The SDE adapter lives in `sde_source`; tests use fakes.
pub trait CatalogSource: Send + Sync {
    fn latest_release(&self) -> BoxFuture<'_, Result<ReleaseInfo, PortError>>;
    fn fetch(&self, release: &ReleaseInfo) -> BoxFuture<'_, Result<CatalogData, PortError>>;
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ImportOutcome {
    Unchanged,
    Imported {
        types: usize,
        regions: usize,
        stations: usize,
    },
}

pub struct CatalogImporter {
    db: Database,
    source: Arc<dyn CatalogSource>,
    clock: Arc<dyn Clock>,
}

impl CatalogImporter {
    #[must_use]
    pub fn new(db: Database, source: Arc<dyn CatalogSource>, clock: Arc<dyn Clock>) -> Self {
        Self { db, source, clock }
    }

    /// Imports the latest release unless the stored fingerprint already matches. The replace is
    /// one transaction: readers see the old catalog or the new one, never a mixture, and a
    /// failure keeps the old one.
    pub async fn import(&self) -> Result<ImportOutcome, MarketError> {
        let latest = self.source.latest_release().await?;
        if store::stored_fingerprint(&self.db).await?.as_deref()
            == Some(latest.fingerprint.as_str())
        {
            return Ok(ImportOutcome::Unchanged);
        }
        let data = self.source.fetch(&latest).await?;
        let counts = store::replace(&self.db, &data, self.clock.now()).await?;
        Ok(ImportOutcome::Imported {
            types: counts.0,
            regions: counts.1,
            stations: counts.2,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::{catalog, clock, test_db, FakeSource};

    async fn count(db: &Database, table: &str) -> i64 {
        let sql = match table {
            "market_data_types" => "SELECT COUNT(*) FROM market_data_types",
            "market_data_stations" => "SELECT COUNT(*) FROM market_data_stations",
            other => panic!("unknown table {other}"),
        };
        sqlx::query_scalar(sql).fetch_one(db.pool()).await.unwrap()
    }

    #[tokio::test]
    async fn imports_catalog_and_marks_marketable() {
        let t = test_db().await;
        let source = FakeSource::new(catalog("R1"));
        let importer = CatalogImporter::new(t.db.clone(), source, clock());
        let outcome = importer.import().await.unwrap();
        assert_eq!(
            outcome,
            ImportOutcome::Imported {
                types: 2,
                regions: 1,
                stations: 1
            }
        );
        let marketable: Vec<(i64, i64)> =
            sqlx::query_as("SELECT type_id, marketable FROM market_data_types ORDER BY type_id")
                .fetch_all(t.db.pool())
                .await
                .unwrap();
        assert_eq!(marketable, vec![(25, 0), (34, 1)]);
    }

    #[tokio::test]
    async fn import_stores_volume_and_missing_is_null() {
        let t = test_db().await;
        let importer = CatalogImporter::new(t.db.clone(), FakeSource::new(catalog("R1")), clock());
        importer.import().await.unwrap();
        let rows: Vec<(i64, Option<i64>)> = sqlx::query_as(
            "SELECT type_id, volume_micro_m3 FROM market_data_types ORDER BY type_id",
        )
        .fetch_all(t.db.pool())
        .await
        .unwrap();
        assert_eq!(rows, vec![(25, None), (34, Some(10_000))]);
    }

    #[tokio::test]
    async fn migration_forces_a_reimport_so_volumes_get_filled() {
        let t = test_db().await;
        // A database as it was before the volume column: release recorded, no volumes.
        let dir = tempfile::tempdir().unwrap();
        let old = Database::connect(&platform_storage::StorageConfig {
            path: dir.path().join("old.db"),
            max_connections: 2,
            busy_timeout: std::time::Duration::from_secs(5),
        })
        .await
        .unwrap();
        old.migrate_to(17).await.unwrap();
        sqlx::query(
            "INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at)
             VALUES (1, 'R1', 'fp-R1', 1)",
        )
        .execute(old.pool())
        .await
        .unwrap();
        old.migrate().await.unwrap();
        let left: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM market_data_sde_release")
            .fetch_one(old.pool())
            .await
            .unwrap();
        assert_eq!(
            left, 0,
            "the next import must not see an unchanged fingerprint"
        );
        drop(t);
    }

    #[tokio::test]
    async fn same_fingerprint_is_noop_without_download() {
        let t = test_db().await;
        let source = FakeSource::new(catalog("R1"));
        let importer = CatalogImporter::new(t.db.clone(), source.clone(), clock());
        importer.import().await.unwrap();
        assert_eq!(importer.import().await.unwrap(), ImportOutcome::Unchanged);
        assert_eq!(*source.fetches.lock().unwrap(), 1);
    }

    #[tokio::test]
    async fn failed_import_rolls_back_and_keeps_old_catalog() {
        let t = test_db().await;
        let source = FakeSource::new(catalog("R1"));
        let importer = CatalogImporter::new(t.db.clone(), source.clone(), clock());
        importer.import().await.unwrap();
        {
            let mut data = source.data.lock().unwrap();
            *data = catalog("R2");
            let dup = data.stations[0].clone();
            data.stations.push(dup); // duplicate primary key fails after types were rewritten
        }
        assert!(importer.import().await.is_err());
        let release: String = sqlx::query_scalar("SELECT release_id FROM market_data_sde_release")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(release, "R1");
        assert_eq!(count(&t.db, "market_data_types").await, 2);
        assert_eq!(count(&t.db, "market_data_stations").await, 1);
    }

    #[tokio::test]
    async fn reimport_replaces_rows() {
        let t = test_db().await;
        let source = FakeSource::new(catalog("R1"));
        let importer = CatalogImporter::new(t.db.clone(), source.clone(), clock());
        importer.import().await.unwrap();
        {
            let mut data = source.data.lock().unwrap();
            *data = catalog("R2");
            data.types.drain(1..);
        }
        importer.import().await.unwrap();
        assert_eq!(count(&t.db, "market_data_types").await, 1);
        let release: String = sqlx::query_scalar("SELECT release_id FROM market_data_sde_release")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(release, "R2");
    }
}
