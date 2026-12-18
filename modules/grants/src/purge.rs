//! Purging what feature sources stored for a character, and remembering what is still owed.

use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};

use kernel::{ErrorCategory, EveCharacterId, PortError, WorkspaceId};
use tokio::sync::OwnedMutexGuard;

use crate::{FeatureRegistry, GrantStats, SqliteGrantStore};

type Key = (String, u64);

/// Serializes the steps that write or delete a character's synced data: a sync commit, a
/// purge of an owed row and a consent that replaces the grant. Without it a sweep that read an
/// owed row could purge data a reconnect had just synced. The app is one process, so a
/// process-wide lock per character is enough; entries nobody holds are dropped on the next call.
pub(crate) async fn lock_character(
    workspace: &WorkspaceId,
    character: EveCharacterId,
) -> OwnedMutexGuard<()> {
    static LOCKS: OnceLock<Mutex<HashMap<Key, Arc<tokio::sync::Mutex<()>>>>> = OnceLock::new();
    let lock = {
        let mut map = LOCKS
            .get_or_init(Mutex::default)
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        map.retain(|_, l| Arc::strong_count(l) > 1);
        map.entry((workspace.as_str().to_owned(), character.get()))
            .or_default()
            .clone()
    };
    lock.lock_owned().await
}

/// Purges the sources of `features` for one character. Every source is tried; the last failure
/// is returned.
pub(crate) async fn purge_sources(
    registry: &FeatureRegistry,
    stats: &GrantStats,
    workspace: &WorkspaceId,
    character: EveCharacterId,
    features: &[String],
) -> Result<(), PortError> {
    let mut failed = None;
    for source in registry.sources_to_purge(features) {
        let purged = source.purge(workspace, character).await;
        stats.purge(if purged.is_ok() { "ok" } else { "error" });
        if let Err(error) = purged {
            tracing::warn!(%error, source = source.spec().source, "purging a source failed");
            failed = Some(error);
        }
    }
    failed.map_or(Ok(()), Err)
}

/// Works through the purges owed by removed grants (of one workspace and character, of one
/// workspace, or of all), clearing each one only after all its sources purged. The last failure
/// is returned; a failed purge stays owed.
pub(crate) async fn settle(
    store: &SqliteGrantStore,
    registry: &FeatureRegistry,
    stats: &GrantStats,
    workspace: Option<&WorkspaceId>,
    character: Option<EveCharacterId>,
) -> Result<(), PortError> {
    let storage = |e: platform_storage::StorageError| {
        PortError::new(ErrorCategory::TransientInfra, e.to_string())
    };
    let owed = store.pending_purges(workspace).await.map_err(storage)?;
    let mut failed = None;
    for item in owed
        .into_iter()
        .filter(|p| character.is_none_or(|c| p.character == c))
    {
        // Held until the row is cleared, so no sync commit or reconnect lands between the
        // check below and the purge.
        let _guard = lock_character(&item.workspace, item.character).await;
        // A reconnect may have created the feature's data again since the row was read. Leave
        // that data alone: purge only what no live grant covers.
        let live = store
            .live_features(&item.workspace, item.character)
            .await
            .map_err(storage)?;
        let features: Vec<String> = item
            .features
            .iter()
            .filter(|f| !live.contains(f))
            .cloned()
            .collect();
        match purge_sources(registry, stats, &item.workspace, item.character, &features).await {
            Ok(()) => store.clear_pending_purge(&item).await.map_err(storage)?,
            Err(error) => failed = Some(error),
        }
    }
    failed.map_or(Ok(()), Err)
}
