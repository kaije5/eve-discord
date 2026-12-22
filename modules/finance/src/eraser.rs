//! Account and character deletion for finance (ADR 0025).

use futures_util::future::BoxFuture;
use kernel::{
    CharacterRemovalListener, ErrorCategory, EveCharacterId, PortError, WorkspaceDataEraser,
    WorkspaceId,
};

use crate::{FinanceError, PgFinanceStore};

fn port(e: &FinanceError) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, e.to_string())
}

/// Removes a workspace's finance records, and a removed character's imported ones.
pub struct FinanceEraser {
    store: PgFinanceStore,
}

impl FinanceEraser {
    #[must_use]
    pub fn new(store: PgFinanceStore) -> Self {
        Self { store }
    }
}

impl WorkspaceDataEraser for FinanceEraser {
    fn module(&self) -> &'static str {
        "finance"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move { self.store.erase_workspace(w).await.map_err(|e| port(&e)) })
    }
}

impl CharacterRemovalListener for FinanceEraser {
    fn character_removed<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store
                .purge_character(w, c)
                .await
                .map(|_| ())
                .map_err(|e| port(&e))
        })
    }
}
