//! Scoped consent (ADR 0029): starting a consent for one character and its features, and
//! finishing it from the shared OAuth callback. Nothing is stored unless EVE returns the same
//! character, the same account (`owner`) and every requested scope to the browser that started it.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, GrantCallback, GrantError, GrantId, GrantView, OneTimeStore,
    SourceStatusView, SyncState, WorkspaceCharacters, WorkspaceId,
};
use platform_storage::StorageError;
use secrecy::{ExposeSecret, SecretString};
use serde::{Deserialize, Serialize};
use url::Url;

use crate::sqlite::NewGrant;
use crate::{Aad, FeatureRegistry, KeyRing, SqliteGrantStore, TokenSource};

/// Every grant consent state starts with this prefix; login states never do. Accounts uses it to
/// route the shared callback.
pub const STATE_PREFIX: &str = "g1.";
const MAX_FEATURES: usize = 16;
const MAX_STATE_LEN: usize = 128;

const EXPIRED: &str =
    "This permission link has expired or was already used. Start again from the app.";
const SESSION: &str = "Finish this from the same browser you started in, signed in to the same workspace. Nothing was saved.";
const MISMATCH: &str =
    "EVE returned a different character or account than the one you chose. Nothing was saved.";
const SCOPES: &str = "EVE did not grant every permission that was requested. Nothing was saved.";
const UNKNOWN_FEATURE: &str = "That permission is not available.";
const OWNER_UNCONFIRMED: &str = "This character must be confirmed once with /eve-login in Discord before it can grant permissions.";

/// Fresh, unpredictable values. Injected so tests are deterministic.
pub trait ConsentSecrets: Send + Sync {
    fn state(&self) -> Result<String, GrantError>;
    /// A PKCE verifier and its S256 challenge.
    fn pkce(&self) -> Result<(SecretString, String), GrantError>;
    fn grant_id(&self) -> Result<GrantId, GrantError>;
}

pub struct GrantsDeps {
    pub store: Arc<SqliteGrantStore>,
    pub registry: Arc<FeatureRegistry>,
    pub tokens: Arc<dyn TokenSource>,
    pub characters: Arc<dyn WorkspaceCharacters>,
    pub one_time: Arc<dyn OneTimeStore>,
    pub keys: Arc<KeyRing>,
    pub clock: Arc<dyn Clock>,
    pub secrets: Arc<dyn ConsentSecrets>,
    /// How long a started consent stays valid.
    pub state_ttl: Duration,
}

/// What a started consent keeps in the one-time store, bound to the workspace that started it.
#[derive(Serialize, Deserialize)]
struct PendingConsent {
    workspace: String,
    character: u64,
    owner_hash: String,
    features: Vec<String>,
    scopes: Vec<String>,
    verifier: String,
}

pub struct GrantsService {
    pub(crate) store: Arc<SqliteGrantStore>,
    pub(crate) registry: Arc<FeatureRegistry>,
    pub(crate) tokens: Arc<dyn TokenSource>,
    pub(crate) characters: Arc<dyn WorkspaceCharacters>,
    pub(crate) one_time: Arc<dyn OneTimeStore>,
    pub(crate) keys: Arc<KeyRing>,
    pub(crate) clock: Arc<dyn Clock>,
    pub(crate) secrets: Arc<dyn ConsentSecrets>,
    pub(crate) state_ttl: Duration,
    pub(crate) stats: Arc<crate::GrantStats>,
}

fn consent_key(state: &str) -> String {
    format!("grants:consent:{state}")
}

pub(crate) fn storage_error(error: &StorageError) -> GrantError {
    tracing::warn!(error = %error, "grants storage failure");
    GrantError::Unavailable
}

impl GrantsService {
    #[must_use]
    pub fn new(deps: GrantsDeps) -> Self {
        Self {
            store: deps.store,
            registry: deps.registry,
            tokens: deps.tokens,
            characters: deps.characters,
            one_time: deps.one_time,
            keys: deps.keys,
            clock: deps.clock,
            secrets: deps.secrets,
            state_ttl: deps.state_ttl,
            stats: Arc::default(),
        }
    }

    /// Counts into `stats` instead of a private set, so one scrape sees the whole module.
    #[must_use]
    pub fn with_stats(mut self, stats: Arc<crate::GrantStats>) -> Self {
        self.stats = stats;
        self
    }

    /// The EVE URL that asks for exactly the scopes of `features` for one of the workspace's own
    /// characters.
    pub async fn start_consent(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
        mut features: Vec<String>,
    ) -> Result<Url, GrantError> {
        features.sort();
        features.dedup();
        if features.len() > MAX_FEATURES {
            return Err(GrantError::Rejected(UNKNOWN_FEATURE));
        }
        let scopes = self
            .registry
            .scopes_for(&features)
            .ok_or(GrantError::Rejected(UNKNOWN_FEATURE))?;
        let owner = self
            .characters
            .owner_of(workspace, character)
            .await
            .map_err(|e| {
                tracing::warn!(category = ?e.category, "character lookup failed");
                GrantError::Unavailable
            })?
            .ok_or(GrantError::NotFound)?
            .ok_or(GrantError::Rejected(OWNER_UNCONFIRMED))?;
        let state = format!("{STATE_PREFIX}{}", self.secrets.state()?);
        let (verifier, challenge) = self.secrets.pkce()?;
        let url = self
            .tokens
            .authorize_url(&state, &challenge, &scopes)
            .await?;
        let pending = serde_json::to_string(&PendingConsent {
            workspace: workspace.as_str().to_owned(),
            character: character.get(),
            owner_hash: owner,
            features,
            scopes,
            verifier: verifier.expose_secret().to_owned(),
        })
        .map_err(|_| GrantError::Unavailable)?;
        let stored = self
            .one_time
            .put(&consent_key(&state), &pending, self.state_ttl)
            .await
            .map_err(|_| GrantError::Unavailable)?;
        if !stored {
            return Err(GrantError::Unavailable);
        }
        Ok(url)
    }

    /// The registered features a player can enable.
    #[must_use]
    pub fn offers(&self) -> Vec<kernel::FeatureOffer> {
        self.registry.offers()
    }

    /// The workspace's grants as shown to their owner.
    pub async fn list(&self, workspace: &WorkspaceId) -> Result<Vec<GrantView>, GrantError> {
        let records = self
            .store
            .for_workspace(workspace)
            .await
            .map_err(|e| storage_error(&e))?;
        let mut views = Vec::with_capacity(records.len());
        for record in records {
            let rows = self
                .store
                .sync_rows(&record.grant_id)
                .await
                .map_err(|e| storage_error(&e))?;
            let sources = self
                .registry
                .sources_for(&record.features)
                .iter()
                .map(|source| {
                    let name = source.spec().source;
                    let row = rows.iter().find(|r| r.source == name);
                    SourceStatusView {
                        source: name.to_owned(),
                        last_complete_at: row.and_then(|r| r.last_complete_at),
                        next_eligible_at: row.and_then(|r| r.next_eligible_at),
                        state: row.map_or(SyncState::Ok, |r| r.state),
                    }
                })
                .collect();
            views.push(GrantView {
                grant_id: record.grant_id,
                character_id: record.character,
                scopes: record.scopes,
                features: record.features,
                status: record.status,
                sources,
            });
        }
        Ok(views)
    }

    async fn complete_inner(
        &self,
        state: &str,
        code: &str,
        session: Option<&WorkspaceId>,
    ) -> Result<GrantId, GrantError> {
        if state.is_empty() || state.len() > MAX_STATE_LEN || !state.starts_with(STATE_PREFIX) {
            return Err(GrantError::Rejected(EXPIRED));
        }
        // Burn the state first: a replay, an expired link and a second browser all end here.
        let raw = self
            .one_time
            .take(&consent_key(state))
            .await
            .map_err(|_| GrantError::Unavailable)?
            .ok_or(GrantError::Rejected(EXPIRED))?;
        let pending: PendingConsent = serde_json::from_str(&raw).map_err(|_| {
            tracing::warn!("stored grant consent could not be read");
            GrantError::Rejected(EXPIRED)
        })?;
        let workspace: WorkspaceId = pending
            .workspace
            .parse()
            .map_err(|_| GrantError::Rejected(EXPIRED))?;
        if session != Some(&workspace) {
            return Err(GrantError::Rejected(SESSION));
        }
        let character = EveCharacterId::new(pending.character);
        let verifier = SecretString::from(pending.verifier);
        let granted = self.tokens.exchange(code, &verifier).await?;
        let identity = &granted.identity;
        if identity.character_id != character
            || identity.owner_hash.as_deref() != Some(pending.owner_hash.as_str())
        {
            return Err(GrantError::Rejected(MISMATCH));
        }
        if !pending.scopes.iter().all(|s| identity.scopes.contains(s)) {
            return Err(GrantError::Rejected(SCOPES));
        }
        // The character may have left this workspace, or changed hands, while the player was at EVE.
        if !self
            .still_member(&workspace, character, &pending.owner_hash)
            .await?
        {
            return Err(GrantError::Rejected(MISMATCH));
        }
        let existing = self
            .store
            .find(&workspace, character)
            .await
            .map_err(|e| storage_error(&e))?;
        let grant_id = match existing {
            Some(record) => record.grant_id,
            None => self.secrets.grant_id()?,
        };
        let sealed = self
            .keys
            .seal(
                &granted.refresh_token,
                &Aad {
                    grant_id: grant_id.clone(),
                    workspace: workspace.clone(),
                    character,
                },
            )
            .map_err(|e| {
                tracing::warn!(error = %e, "sealing a refresh token failed");
                GrantError::Unavailable
            })?;
        let sources = self
            .registry
            .sources_for(&pending.features)
            .iter()
            .map(|source| {
                let spec = source.spec();
                (spec.source.to_owned(), spec.interval)
            })
            .collect();
        let owner_hash = pending.owner_hash.clone();
        let storing = crate::purge::lock_character(&workspace, character).await;
        let record = self
            .store
            .upsert_connected(&NewGrant {
                grant_id: grant_id.clone(),
                workspace: workspace.clone(),
                character,
                owner_hash: pending.owner_hash,
                scopes: pending.scopes,
                features: pending.features,
                sealed,
                now: self.clock.now(),
                sources,
            })
            .await
            .map_err(|e| storage_error(&e))?;
        drop(storing);
        // The membership check above and this write are separate steps, and a removal can land
        // between them. Accounts takes a character out of the workspace first and tells the
        // removal listener afterwards, so checking again once the grant is stored closes the
        // gap: if the character is still a member now, the listener has not run yet and will
        // find this grant; if it is not, this grant is undone here.
        if !self
            .still_member(&workspace, character, &owner_hash)
            .await?
        {
            if let Err(error) = self.remove_grant(&record).await {
                tracing::warn!(%error, "undoing a consent for a removed character failed");
            }
            return Err(GrantError::Rejected(MISMATCH));
        }
        Ok(grant_id)
    }

    async fn still_member(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
        owner_hash: &str,
    ) -> Result<bool, GrantError> {
        let current = self
            .characters
            .owner_of(workspace, character)
            .await
            .map_err(|_| GrantError::Unavailable)?;
        Ok(current == Some(Some(owner_hash.to_owned())))
    }
}

impl GrantCallback for GrantsService {
    fn owns_state(&self, state: &str) -> bool {
        state.starts_with(STATE_PREFIX)
    }

    fn complete<'a>(
        &'a self,
        state: &'a str,
        code: &'a str,
        session: Option<&'a WorkspaceId>,
    ) -> BoxFuture<'a, Result<GrantId, GrantError>> {
        Box::pin(self.complete_inner(state, code, session))
    }

    fn cancel<'a>(&'a self, state: &'a str) -> BoxFuture<'a, ()> {
        Box::pin(async move {
            if state.len() <= MAX_STATE_LEN && state.starts_with(STATE_PREFIX) {
                // Best effort: an unreadable store only leaves the state to expire.
                let _ = self.one_time.take(&consent_key(state)).await;
            }
        })
    }
}

#[cfg(test)]
mod tests {
    use crate::testkit::*;
    use kernel::{EveCharacterId, GrantCallback, GrantError, GrantStatus};
    use std::sync::atomic::Ordering;

    fn character() -> EveCharacterId {
        EveCharacterId::new(CHARACTER)
    }

    fn state_of(url: &url::Url) -> String {
        url.query_pairs()
            .find(|(k, _)| k == "state")
            .unwrap()
            .1
            .into_owned()
    }

    async fn begin(h: &Harness) -> String {
        let url = h
            .svc
            .start_consent(&ws(WS), character(), vec!["assets".into()])
            .await
            .unwrap();
        state_of(&url)
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn start_consent_requests_exactly_the_feature_scopes() {
        let h = harness().await;
        let url = h
            .svc
            .start_consent(&ws(WS), character(), vec!["assets".into()])
            .await
            .unwrap();
        let scope = url.query_pairs().find(|(k, _)| k == "scope").unwrap().1;
        assert_eq!(scope, ASSETS_SCOPE);
        assert!(state_of(&url).starts_with("g1."));
        assert!(h.svc.owns_state(&state_of(&url)));
        assert!(!h.svc.owns_state("some-login-state"));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn start_consent_for_unregistered_feature_is_rejected() {
        let h = harness().await;
        let err = h
            .svc
            .start_consent(&ws(WS), character(), vec!["wallet".into()])
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        let err = h
            .svc
            .start_consent(&ws(WS), character(), vec![])
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn start_consent_for_foreign_character_is_not_found() {
        let h = harness().await;
        let err = h
            .svc
            .start_consent(&ws(OTHER_WS), character(), vec!["assets".into()])
            .await
            .unwrap_err();
        assert_eq!(err, GrantError::NotFound);
        assert!(h.sso.authorize_calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn start_consent_for_unconfirmed_owner_is_rejected() {
        let h = harness().await;
        h.characters.set(WS, CHARACTER, None);
        let err = h
            .svc
            .start_consent(&ws(WS), character(), vec!["assets".into()])
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_connects_and_stores_only_ciphertext() {
        let h = harness().await;
        let state = begin(&h).await;
        let id = h.svc.complete(&state, "code", Some(&ws(WS))).await.unwrap();
        let record = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(record.generation.0, 1);
        assert_eq!(record.status, GrantStatus::Active);
        assert_eq!(record.features, vec!["assets".to_owned()]);
        assert_eq!(record.scopes, vec![ASSETS_SCOPE.to_owned()]);
        assert!(!record
            .sealed
            .bytes
            .windows(15)
            .any(|w| w == b"refresh-token-1"));
        assert_eq!(record.sealed.key_id, h.keys.current_key_id());
        assert_eq!(record.owner_hash, OWNER);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_with_wrong_character_stores_nothing() {
        let h = harness().await;
        let state = begin(&h).await;
        h.sso.identity.lock().unwrap().character = 42;
        let err = h
            .svc
            .complete(&state, "code", Some(&ws(WS)))
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_with_changed_owner_stores_nothing() {
        let h = harness().await;
        let state = begin(&h).await;
        // The character moved to another EVE account between start and callback.
        h.sso.identity.lock().unwrap().owner = Some("owner-hash-2".to_owned());
        let err = h
            .svc
            .complete(&state, "code", Some(&ws(WS)))
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_when_character_left_the_workspace_stores_nothing() {
        let h = harness().await;
        let state = begin(&h).await;
        h.characters.remove(WS, CHARACTER);
        let err = h
            .svc
            .complete(&state, "code", Some(&ws(WS)))
            .await
            .unwrap_err();
        assert!(matches!(
            err,
            GrantError::Rejected(_) | GrantError::NotFound
        ));
        assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_missing_a_requested_scope_stores_nothing() {
        let h = harness().await;
        let state = begin(&h).await;
        h.sso.identity.lock().unwrap().scopes = vec![];
        let err = h
            .svc
            .complete(&state, "code", Some(&ws(WS)))
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_from_other_workspace_session_is_refused_and_burns_state() {
        let h = harness().await;
        let state = begin(&h).await;
        let err = h
            .svc
            .complete(&state, "code", Some(&ws(OTHER_WS)))
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert_eq!(h.sso.exchanges.load(Ordering::SeqCst), 0);
        // The state is gone: the rightful browser cannot reuse it either.
        let again = h.svc.complete(&state, "code", Some(&ws(WS))).await;
        assert!(matches!(again, Err(GrantError::Rejected(_))));
        assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_without_session_is_refused() {
        let h = harness().await;
        let state = begin(&h).await;
        let err = h.svc.complete(&state, "code", None).await.unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert_eq!(h.sso.exchanges.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replayed_state_is_refused() {
        let h = harness().await;
        let state = begin(&h).await;
        h.svc.complete(&state, "code", Some(&ws(WS))).await.unwrap();
        let again = h.svc.complete(&state, "code", Some(&ws(WS))).await;
        assert!(matches!(again, Err(GrantError::Rejected(_))));
        assert_eq!(h.sso.exchanges.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn cancel_burns_the_state() {
        let h = harness().await;
        let state = begin(&h).await;
        h.svc.cancel(&state).await;
        let again = h.svc.complete(&state, "code", Some(&ws(WS))).await;
        assert!(matches!(again, Err(GrantError::Rejected(_))));
        assert_eq!(h.sso.exchanges.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_state_is_refused() {
        let h = harness().await;
        let err = h
            .svc
            .complete("g1.unknown", "code", Some(&ws(WS)))
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reconnect_same_character_bumps_generation_and_replaces_ciphertext() {
        let h = harness().await;
        let first = h
            .svc
            .complete(&begin(&h).await, "code", Some(&ws(WS)))
            .await
            .unwrap();
        let before = h.store.get(&first).await.unwrap().unwrap();
        h.sso.identity.lock().unwrap().refresh_token = "refresh-token-2".to_owned();
        let second = h
            .svc
            .complete(&begin(&h).await, "code", Some(&ws(WS)))
            .await
            .unwrap();
        assert_eq!(first, second);
        let after = h.store.get(&second).await.unwrap().unwrap();
        assert_eq!(after.generation.0, before.generation.0 + 1);
        assert_ne!(after.sealed.bytes, before.sealed.bytes);
        assert_eq!(h.store.for_workspace(&ws(WS)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn list_never_exposes_tokens() {
        let h = harness().await;
        h.svc
            .complete(&begin(&h).await, "code", Some(&ws(WS)))
            .await
            .unwrap();
        let views = h.svc.list(&ws(WS)).await.unwrap();
        assert_eq!(views.len(), 1);
        assert_eq!(views[0].sources.len(), 1);
        assert_eq!(views[0].sources[0].source, "assets");
        let shown = format!("{views:?}");
        assert!(!shown.contains("refresh-token-1"));
        assert!(!shown.contains("Sealed"));
        // Another workspace sees nothing.
        assert!(h.svc.list(&ws(OTHER_WS)).await.unwrap().is_empty());
    }
}
