//! Account and character deletion for obligations (ADR 0025).

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    CatalogLookup, CharacterRemovalListener, Clock, ErrorCategory, EveCharacterId, MarketDemand,
    PortError, WorkspaceDataEraser, WorkspaceId,
};

use crate::demand::DemandPublisher;
use crate::{ContractsError, SqliteContractsStore};

fn port(e: &ContractsError) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, e.to_string())
}

/// Removes a workspace's obligations and releases the market holds they caused.
pub struct ContractsEraser {
    store: SqliteContractsStore,
    publisher: DemandPublisher,
}

impl ContractsEraser {
    /// `catalog` and `clock` let a removed character's holds be recomputed from what is left.
    #[must_use]
    pub fn new(
        store: SqliteContractsStore,
        demand: Arc<dyn MarketDemand>,
        catalog: Arc<dyn CatalogLookup>,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            publisher: DemandPublisher::new(store.clone(), demand, catalog, clock),
            store,
        }
    }
}

impl WorkspaceDataEraser for ContractsEraser {
    fn module(&self) -> &'static str {
        "contracts"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            let removed = self.store.erase_workspace(w).await.map_err(|e| port(&e))?;
            self.publisher.release_all(w).await.map_err(|e| port(&e))?;
            Ok(removed)
        })
    }
}

impl CharacterRemovalListener for ContractsEraser {
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store
                .purge_character(w, c)
                .await
                .map_err(|e| port(&e))?;
            self.publisher.refresh(w).await.map_err(|e| port(&e))
        })
    }
}
