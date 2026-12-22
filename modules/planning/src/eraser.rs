//! Account deletion for planning (ADR 0025). Planning keeps no credential and no data that
//! belongs to a character, so removing a character needs no hook: a goal that names a removed
//! character's stock simply finds none available, and the pilot edits or cancels it.

use futures_util::future::BoxFuture;
use kernel::{ErrorCategory, PortError, WorkspaceDataEraser, WorkspaceId};

use crate::PlanningStore;

/// Removes every planning row of a deleted workspace.
pub struct PlanningEraser {
    store: PlanningStore,
}

impl PlanningEraser {
    #[must_use]
    pub fn new(store: PlanningStore) -> Self {
        Self { store }
    }
}

impl WorkspaceDataEraser for PlanningEraser {
    fn module(&self) -> &'static str {
        "planning"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            self.store
                .erase_workspace(w)
                .await
                .map_err(|e| PortError::new(ErrorCategory::TransientInfra, e.to_string()))
        })
    }
}
