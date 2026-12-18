//! Declares the markets open item exchanges need, so market data collects them (ADR 0021).
//! Holders are named `contracts:<workspace>:<region>:<type>`; the whole set of a workspace is
//! replaced in one call, so a refresh after any change is idempotent.

use std::collections::{BTreeMap, HashMap};
use std::sync::Arc;

use kernel::{CatalogLookup, Clock, MarketDemand, MarketId, RegionId, WorkspaceId};

use crate::{phase, ContractsError, ItemKind, ItemsState, Phase, SqliteContractsStore};

/// Markets one workspace may hold; more are simply not appraised.
pub const MAX_HOLDS: usize = 100;

// Serialize reads and publications with erasure in the companion process. A repair that
// started before an account deletion must not recreate holds after the eraser releases them.
static DEMAND_WRITE: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

pub(crate) fn prefix(w: &WorkspaceId) -> String {
    format!("contracts:{}:", w.as_str())
}

fn port(e: &kernel::PortError) -> ContractsError {
    ContractsError::Storage(e.to_string())
}

pub struct DemandPublisher {
    store: SqliteContractsStore,
    demand: Arc<dyn MarketDemand>,
    catalog: Arc<dyn CatalogLookup>,
    clock: Arc<dyn Clock>,
}

impl DemandPublisher {
    #[must_use]
    pub fn new(
        store: SqliteContractsStore,
        demand: Arc<dyn MarketDemand>,
        catalog: Arc<dyn CatalogLookup>,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            store,
            demand,
            catalog,
            clock,
        }
    }

    /// Makes the holds of `w` exactly the markets of its open item exchanges.
    pub async fn refresh(&self, w: &WorkspaceId) -> Result<(), ContractsError> {
        let _guard = DEMAND_WRITE.lock().await;
        let now = self.clock.now();
        let obligations = self.store.list(w).await?;
        let mut regions: HashMap<u64, Option<RegionId>> = HashMap::new();
        let mut wanted: BTreeMap<(u32, u32), MarketId> = BTreeMap::new();
        for o in &obligations {
            let open = matches!(
                phase(o.status, o.deadline_at, now),
                Phase::Open | Phase::InProgress | Phase::Overdue
            );
            if !open || o.items_state != ItemsState::Known {
                continue;
            }
            let Some(start) = o.start_location_id else {
                continue;
            };
            let region = match regions.get(&start) {
                Some(known) => *known,
                None => {
                    let found = self
                        .catalog
                        .station(start)
                        .await
                        .map_err(|e| port(&e))?
                        .map(|s| s.region_id);
                    regions.insert(start, found);
                    found
                }
            };
            let Some(region) = region else { continue };
            for item in o.items.iter().filter(|i| i.kind == ItemKind::Stack) {
                wanted.insert(
                    (region.get(), item.type_id.get()),
                    MarketId {
                        region,
                        type_id: item.type_id,
                    },
                );
            }
        }
        let base = prefix(w);
        let holds: Vec<(String, MarketId)> = wanted
            .into_iter()
            .take(MAX_HOLDS)
            .map(|((region, type_id), market)| (format!("{base}{region}:{type_id}"), market))
            .collect();
        self.demand
            .replace_holds(base, holds)
            .await
            .map_err(|e| port(&e))
            .map(|_| ())
    }

    /// Rebuilds demand after failed publications and clock-driven expiry.
    pub async fn repair_all(&self) -> Result<(), ContractsError> {
        let mut result = Ok(());
        for workspace in self.store.workspace_ids().await? {
            if let Err(error) = self.refresh(&workspace).await {
                result = Err(error);
            }
        }
        result
    }

    /// Releases every hold of `w`.
    pub async fn release_all(&self, w: &WorkspaceId) -> Result<(), ContractsError> {
        let _guard = DEMAND_WRITE.lock().await;
        self.demand
            .replace_holds(prefix(w), Vec::new())
            .await
            .map_err(|e| port(&e))
            .map(|_| ())
    }
}
