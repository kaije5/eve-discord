//! Adapter from `platform-eve`'s SDE client to the catalog source port.

use std::sync::Mutex;

use futures_util::future::BoxFuture;
use kernel::{ErrorCategory, PortError};
use platform_eve::{SdeClient, SdeError, SdeRelease};

use crate::catalog::{
    CatalogData, CatalogRegion, CatalogSource, CatalogStation, CatalogType, ReleaseInfo,
};

pub struct SdeCatalogSource {
    client: SdeClient,
    last: Mutex<Option<SdeRelease>>,
}

impl SdeCatalogSource {
    #[must_use]
    pub fn new(client: SdeClient) -> Self {
        Self {
            client,
            last: Mutex::new(None),
        }
    }
}

fn port_error(error: &SdeError) -> PortError {
    let category = match error {
        SdeError::Http(_) | SdeError::Gzip => ErrorCategory::TransientInfra,
        SdeError::Status(code) if *code >= 500 || *code == 429 => ErrorCategory::TransientInfra,
        SdeError::Status(_) | SdeError::TooLarge => ErrorCategory::PermanentInfra,
        SdeError::Parse { .. } | SdeError::Missing(_) => ErrorCategory::UpstreamProtocol,
    };
    PortError::new(category, error.to_string())
}

fn fingerprint(release: &SdeRelease) -> String {
    release
        .table_versions
        .iter()
        .map(|(table, version)| format!("{table}={version}"))
        .collect::<Vec<_>>()
        .join(";")
}

impl CatalogSource for SdeCatalogSource {
    fn latest_release(&self) -> BoxFuture<'_, Result<ReleaseInfo, PortError>> {
        Box::pin(async move {
            let release = self.client.release().await.map_err(|e| port_error(&e))?;
            let info = ReleaseInfo {
                id: release.id.clone(),
                fingerprint: fingerprint(&release),
            };
            if let Ok(mut last) = self.last.lock() {
                *last = Some(release);
            }
            Ok(info)
        })
    }

    fn fetch(&self, release: &ReleaseInfo) -> BoxFuture<'_, Result<CatalogData, PortError>> {
        let wanted = release.clone();
        Box::pin(async move {
            let cached = self
                .last
                .lock()
                .ok()
                .and_then(|last| last.clone())
                .filter(|r| r.id == wanted.id);
            let release = match cached {
                Some(release) => release,
                None => self.client.release().await.map_err(|e| port_error(&e))?,
            };
            let info = ReleaseInfo {
                id: release.id.clone(),
                fingerprint: fingerprint(&release),
            };
            let catalog = self
                .client
                .fetch_catalog(release)
                .await
                .map_err(|e| port_error(&e))?;
            Ok(CatalogData {
                release: info,
                types: catalog
                    .types
                    .into_iter()
                    .map(|t| CatalogType {
                        type_id: t.type_id,
                        name: t.name,
                        market_group_id: t.market_group_id,
                        published: t.published,
                        volume_micro_m3: t.volume_micro_m3,
                        category_id: t.category_id,
                    })
                    .collect(),
                regions: catalog
                    .regions
                    .into_iter()
                    .map(|r| CatalogRegion {
                        region_id: r.region_id,
                        name: r.name,
                    })
                    .collect(),
                stations: catalog
                    .stations
                    .into_iter()
                    .map(|s| CatalogStation {
                        station_id: s.station_id,
                        name: s.name,
                        region_id: s.region_id,
                    })
                    .collect(),
            })
        })
    }
}
