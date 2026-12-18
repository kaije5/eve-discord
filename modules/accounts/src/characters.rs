//! What accounts tells the grants module about characters: whether one belongs to a workspace
//! and which EVE account owned it when it was linked. It is built from the store alone, before
//! the service, so the grants module can be wired in without a cycle.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{ErrorCategory, EveCharacterId, PortError, WorkspaceCharacters, WorkspaceId};

use crate::AccountStore;

pub struct AccountCharacters {
    store: Arc<dyn AccountStore>,
}

impl AccountCharacters {
    #[must_use]
    pub fn new(store: Arc<dyn AccountStore>) -> Self {
        Self { store }
    }
}

impl WorkspaceCharacters for AccountCharacters {
    fn owner_of<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<Option<String>>, PortError>> {
        Box::pin(async move {
            self.store.character_owner(w, c).await.map_err(|error| {
                tracing::warn!(%error, "could not read a character owner");
                PortError::new(ErrorCategory::TransientInfra, "character lookup failed")
            })
        })
    }
}

impl kernel::WorkspaceDiscord for AccountCharacters {
    fn discord_user<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Option<kernel::DiscordUserId>, PortError>> {
        Box::pin(async move {
            self.store
                .workspace(w)
                .await
                .map(|record| record.and_then(|r| r.discord_user))
                .map_err(|error| {
                    tracing::warn!(%error, "could not read a workspace's Discord user");
                    PortError::new(ErrorCategory::TransientInfra, "workspace lookup failed")
                })
        })
    }
}
