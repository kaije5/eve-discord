//! Access tokens for feature modules (ADR 0029). The refresh token is opened from its ciphertext
//! only inside a refresh, under a per-character lease, and never leaves this module. Access
//! tokens live in process memory until shortly before they expire.
//!
//! How grants talks to EVE SSO is the [`TokenSource`] trait; the adapter over `platform-eve`
//! lives in `eve_adapter`, tests use a fake.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    AccessToken, AccessTokens, Clock, EveCharacterId, GrantError, GrantStatus, PortError,
    WorkspaceId,
};
use platform_eve::GrantTokens;
use platform_storage::StorageError;
use secrecy::{ExposeSecret, SecretString};
use url::Url;

use crate::{Aad, KeyRing, SqliteGrantStore};

/// A new access token is fetched when the cached one has less than this left.
const REFRESH_MARGIN_MS: i64 = 60_000;
const LEASE_TTL: Duration = Duration::from_secs(30);

const RECONNECT: &str = "EVE no longer honors this permission. Connect the character again.";
const NOT_ENABLED: &str = "That permission is not enabled for this character.";
const CHANGED_HANDS: &str =
    "EVE reports a different character or account. The permission was removed.";

/// A held cross-process lease. Release is explicit because it is asynchronous.
pub trait LeaseGuard: Send {
    fn release(self: Box<Self>) -> BoxFuture<'static, ()>;
}

/// Leases that serialize token refresh for one character across processes (Redis in production).
pub trait CharacterLeases: Send + Sync {
    /// `None` when someone else holds the lease.
    fn acquire<'a>(
        &'a self,
        key: &'a str,
        ttl: Duration,
    ) -> BoxFuture<'a, Result<Option<Box<dyn LeaseGuard>>, PortError>>;
}

pub trait TokenSource: Send + Sync {
    /// The EVE URL that asks for exactly `scopes`.
    fn authorize_url<'a>(
        &'a self,
        state: &'a str,
        challenge: &'a str,
        scopes: &'a [String],
    ) -> BoxFuture<'a, Result<Url, GrantError>>;

    /// Trades the callback code for validated tokens, refresh token included.
    fn exchange<'a>(
        &'a self,
        code: &'a str,
        verifier: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>>;

    /// Trades a refresh token for a new access token. `Rejected` means EVE no longer honors the
    /// grant; `Unavailable` means try again later.
    fn refresh<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<GrantTokens, GrantError>>;

    /// Asks EVE to revoke a refresh token. Best effort: the caller has already deleted its copy.
    fn revoke<'a>(
        &'a self,
        refresh_token: &'a SecretString,
    ) -> BoxFuture<'a, Result<(), GrantError>>;
}

pub struct TokenDeps {
    pub store: Arc<SqliteGrantStore>,
    pub keys: Arc<KeyRing>,
    pub tokens: Arc<dyn TokenSource>,
    pub leases: Arc<dyn CharacterLeases>,
    pub registry: Arc<crate::FeatureRegistry>,
    pub clock: Arc<dyn Clock>,
}

type CacheKey = (String, u64);

pub struct TokenService {
    store: Arc<SqliteGrantStore>,
    keys: Arc<KeyRing>,
    tokens: Arc<dyn TokenSource>,
    leases: Arc<dyn CharacterLeases>,
    registry: Arc<crate::FeatureRegistry>,
    clock: Arc<dyn Clock>,
    cache: Mutex<HashMap<CacheKey, AccessToken>>,
    /// One async lock per grant: concurrent callers in this process share a single refresh.
    locks: Mutex<HashMap<String, Arc<tokio::sync::Mutex<()>>>>,
    stats: Arc<crate::GrantStats>,
}

fn storage(error: &StorageError) -> GrantError {
    tracing::warn!(error = %error, "grants storage failure");
    GrantError::Unavailable
}

impl TokenService {
    #[must_use]
    pub fn new(deps: TokenDeps) -> Self {
        Self {
            store: deps.store,
            keys: deps.keys,
            tokens: deps.tokens,
            leases: deps.leases,
            registry: deps.registry,
            clock: deps.clock,
            cache: Mutex::new(HashMap::new()),
            locks: Mutex::new(HashMap::new()),
            stats: Arc::default(),
        }
    }

    /// Counts refresh outcomes into `stats` instead of a private set.
    #[must_use]
    pub fn with_stats(mut self, stats: Arc<crate::GrantStats>) -> Self {
        self.stats = stats;
        self
    }

    fn cached(&self, key: &CacheKey) -> Option<AccessToken> {
        let cache = self.cache.lock().ok()?;
        let token = cache.get(key)?;
        let left = token.expires_at.as_i64() - self.clock.now().as_i64();
        (left > REFRESH_MARGIN_MS).then(|| token.clone())
    }

    fn remember(&self, key: CacheKey, token: AccessToken) {
        if let Ok(mut cache) = self.cache.lock() {
            // Older generations of the same grant can never be served again.
            cache.retain(|(id, _), _| *id != key.0);
            cache.insert(key, token);
        }
    }

    fn lock_for(&self, grant_id: &str) -> Arc<tokio::sync::Mutex<()>> {
        let mut locks = self
            .locks
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        locks.entry(grant_id.to_owned()).or_default().clone()
    }

    async fn access_token_inner(
        &self,
        workspace: &WorkspaceId,
        character: EveCharacterId,
        feature: &str,
    ) -> Result<AccessToken, GrantError> {
        let record = self
            .store
            .find(workspace, character)
            .await
            .map_err(|e| storage(&e))?
            .ok_or(GrantError::NotFound)?;
        if !record.features.iter().any(|f| f == feature) {
            return Err(GrantError::Rejected(NOT_ENABLED));
        }
        if record.status == GrantStatus::NeedsReauth {
            return Err(GrantError::Rejected(RECONNECT));
        }
        let key = (record.grant_id.as_str().to_owned(), record.generation.0);
        if let Some(token) = self.cached(&key) {
            return Ok(token);
        }
        let lock = self.lock_for(record.grant_id.as_str());
        let _serialized = lock.lock().await;
        if let Some(token) = self.cached(&key) {
            return Ok(token);
        }
        // The lease comes first, and the grant is read only after it: another process may have
        // refreshed and stored a rotated token while this one waited, and refreshing with the
        // copy read earlier would present a token EVE has already replaced.
        let lease_key = format!("grants-refresh:{workspace}:{}", character.get());
        let lease = self
            .leases
            .acquire(&lease_key, LEASE_TTL)
            .await
            .map_err(|e| {
                tracing::warn!(category = ?e.category, "refresh lease unavailable");
                GrantError::Unavailable
            })?
            .ok_or(GrantError::Unavailable)?;
        let record = match self.store.get(&record.grant_id).await {
            Ok(Some(record)) => record,
            Ok(None) => {
                lease.release().await;
                return Err(GrantError::NotFound);
            }
            Err(error) => {
                lease.release().await;
                return Err(storage(&error));
            }
        };
        if record.status == GrantStatus::NeedsReauth {
            lease.release().await;
            return Err(GrantError::Rejected(RECONNECT));
        }
        // A rotation by another process may have produced a usable token meanwhile.
        let key = (record.grant_id.as_str().to_owned(), record.generation.0);
        if let Some(token) = self.cached(&key) {
            lease.release().await;
            return Ok(token);
        }
        let result = self.refresh(&record).await;
        self.stats.refresh(match &result {
            Ok(_) => "ok",
            Err(GrantError::Rejected(m)) if *m == CHANGED_HANDS => "owner_changed",
            Err(GrantError::Rejected(_)) => "rejected",
            Err(GrantError::NotFound) => "dropped",
            Err(GrantError::Unavailable) => "error",
        });
        lease.release().await;
        result
    }

    async fn refresh(&self, record: &crate::GrantRecord) -> Result<AccessToken, GrantError> {
        let aad = Aad {
            grant_id: record.grant_id.clone(),
            workspace: record.workspace.clone(),
            character: record.character,
        };
        let refresh_token = self.keys.open(&record.sealed, &aad).map_err(|e| {
            // Fail closed: nothing is refreshed or changed when the key is missing or wrong.
            tracing::warn!(error = %e, "a stored credential cannot be opened");
            GrantError::Unavailable
        })?;
        let granted = match self.tokens.refresh(&refresh_token).await {
            Ok(granted) => granted,
            Err(GrantError::Rejected(_)) => {
                // Only the connection this refresh belongs to is marked: a reconnect that
                // happened meanwhile has a new generation and keeps working.
                let marked = self
                    .store
                    .mark_needs_reauth(&record.grant_id, record.generation, self.clock.now())
                    .await
                    .map_err(|e| storage(&e))?;
                return Err(if marked {
                    GrantError::Rejected(RECONNECT)
                } else {
                    GrantError::NotFound
                });
            }
            Err(other) => return Err(other),
        };
        let identity = &granted.identity;
        if identity.character_id != record.character
            || identity.owner_hash.as_deref() != Some(record.owner_hash.as_str())
        {
            tracing::warn!(
                "a refreshed token names another character or account; removing the grant"
            );
            let removed = self
                .store
                .delete_if_current(&record.grant_id, record.generation)
                .await
                .map_err(|e| storage(&e))?;
            if removed.is_none() {
                // Reconnected or disconnected meanwhile: this answer is about an older grant.
                return Err(GrantError::NotFound);
            }
            // What the sources fetched for the old owner goes too. A failed purge stays owed
            // (`grants_pending_purges`) and is retried by the sweep and by erasure.
            if let Err(error) = crate::purge::settle(
                &self.store,
                &self.registry,
                &self.stats,
                Some(&record.workspace),
                Some(record.character),
            )
            .await
            {
                tracing::warn!(%error, "purging after an owner change failed; it stays owed");
            }
            return Err(GrantError::Rejected(CHANGED_HANDS));
        }
        let rotated = granted.refresh_token.expose_secret() != refresh_token.expose_secret();
        let still_ours = if rotated {
            let sealed = self.keys.seal(&granted.refresh_token, &aad).map_err(|e| {
                tracing::warn!(error = %e, "sealing a refresh token failed");
                GrantError::Unavailable
            })?;
            self.store
                .replace_ciphertext(
                    &record.grant_id,
                    record.generation,
                    &sealed,
                    self.clock.now(),
                )
                .await
        } else {
            self.store
                .is_current(&record.grant_id, record.generation)
                .await
        }
        .map_err(|e| storage(&e))?;
        if !still_ours {
            // Disconnected or reauthorized while EVE answered: the result is dropped.
            return Err(GrantError::NotFound);
        }
        let token = AccessToken {
            token: granted.access_token,
            expires_at: granted.expires_at,
        };
        self.remember(
            (record.grant_id.as_str().to_owned(), record.generation.0),
            token.clone(),
        );
        Ok(token)
    }
}

impl AccessTokens for TokenService {
    fn access_token<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
        feature: &'a str,
    ) -> BoxFuture<'a, Result<AccessToken, GrantError>> {
        Box::pin(self.access_token_inner(w, c, feature))
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::Ordering;
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{AccessTokens, EveCharacterId, GrantError, GrantStatus};
    use secrecy::ExposeSecret;

    use crate::testkit::*;
    use crate::{Aad, KeyRing};

    fn character() -> EveCharacterId {
        EveCharacterId::new(CHARACTER)
    }

    async fn token(h: &Harness) -> Result<kernel::AccessToken, GrantError> {
        h.tokens.access_token(&ws(WS), character(), "assets").await
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn valid_cached_token_is_reused() {
        let h = harness().await;
        connect(&h).await;
        let a = token(&h).await.unwrap();
        let b = token(&h).await.unwrap();
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 1);
        assert_eq!(a.token.expose_secret(), b.token.expose_secret());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn two_concurrent_requests_make_one_upstream_refresh() {
        let h = harness().await;
        connect(&h).await;
        let (a, b) = tokio::join!(token(&h), token(&h));
        assert_eq!(
            a.unwrap().token.expose_secret(),
            b.unwrap().token.expose_secret()
        );
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn token_inside_the_margin_is_refreshed() {
        let h = harness().await;
        connect(&h).await;
        token(&h).await.unwrap();
        h.clock.advance(Duration::from_secs(600));
        token(&h).await.unwrap();
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 1, "still valid");
        // 30 s before expiry is inside the 60 s margin.
        h.clock.advance(Duration::from_secs(570));
        let fresh = token(&h).await.unwrap();
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 2);
        assert_eq!(fresh.token.expose_secret(), "access-token-r2");
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rotated_refresh_token_replaces_ciphertext() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().rotated = Some("refresh-token-2".to_owned());
        token(&h).await.unwrap();
        let record = h.store.get(&id).await.unwrap().unwrap();
        let aad = Aad {
            grant_id: id,
            workspace: ws(WS),
            character: character(),
        };
        let opened = h.keys.open(&record.sealed, &aad).unwrap();
        assert_eq!(opened.expose_secret(), "refresh-token-2");
        h.clock.advance(Duration::from_secs(1190));
        token(&h).await.unwrap();
        assert_eq!(
            h.sso.refresh_seen.lock().unwrap().clone(),
            vec!["refresh-token-1".to_owned(), "refresh-token-2".to_owned()]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn refresh_after_disconnect_is_dropped() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().rotated = Some("refresh-token-2".to_owned());
        let store = h.store.clone();
        let doomed = id.clone();
        *h.sso.refresh_hook.lock().unwrap() = Some(Arc::new(move || {
            let (store, doomed) = (store.clone(), doomed.clone());
            Box::pin(async move {
                store.delete(&doomed).await.unwrap();
            })
        }));
        assert_eq!(token(&h).await.unwrap_err(), GrantError::NotFound);
        assert!(h.store.get(&id).await.unwrap().is_none());
        // Nothing was cached for the deleted grant either.
        assert_eq!(token(&h).await.unwrap_err(), GrantError::NotFound);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn invalid_grant_marks_needs_reauth() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().fail = Some(GrantError::Rejected("reconnect"));
        assert!(matches!(token(&h).await, Err(GrantError::Rejected(_))));
        let record = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(record.status, GrantStatus::NeedsReauth);
        // A grant that needs reauthorization is not retried against EVE.
        assert!(matches!(token(&h).await, Err(GrantError::Rejected(_))));
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn changed_owner_deletes_grant() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().owner = Some("owner-hash-2".to_owned());
        assert!(matches!(token(&h).await, Err(GrantError::Rejected(_))));
        assert!(h.store.get(&id).await.unwrap().is_none());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn token_of_another_character_deletes_grant() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().character = 42;
        assert!(matches!(token(&h).await, Err(GrantError::Rejected(_))));
        assert!(h.store.get(&id).await.unwrap().is_none());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_key_fails_closed_and_keeps_row() {
        let h = harness().await;
        let id = connect(&h).await;
        let other = token_service(&h, Arc::new(KeyRing::new([1; 32], None)));
        let err = other
            .access_token(&ws(WS), character(), "assets")
            .await
            .unwrap_err();
        assert_eq!(err, GrantError::Unavailable);
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 0);
        assert!(h.store.get(&id).await.unwrap().is_some());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn feature_not_enabled_is_rejected() {
        let h = harness().await;
        connect(&h).await;
        let err = h
            .tokens
            .access_token(&ws(WS), character(), "wallet")
            .await
            .unwrap_err();
        assert!(matches!(err, GrantError::Rejected(_)));
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn other_workspace_or_unknown_character_is_not_found() {
        let h = harness().await;
        connect(&h).await;
        assert_eq!(
            h.tokens
                .access_token(&ws(OTHER_WS), character(), "assets")
                .await
                .unwrap_err(),
            GrantError::NotFound
        );
        assert_eq!(
            h.tokens
                .access_token(&ws(WS), EveCharacterId::new(1), "assets")
                .await
                .unwrap_err(),
            GrantError::NotFound
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn transient_failure_is_unavailable_and_keeps_grant() {
        let h = harness().await;
        let id = connect(&h).await;
        h.sso.refresh_plan.lock().unwrap().fail = Some(GrantError::Unavailable);
        assert_eq!(token(&h).await.unwrap_err(), GrantError::Unavailable);
        let record = h.store.get(&id).await.unwrap().unwrap();
        assert_eq!(record.status, GrantStatus::Active);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn lease_held_elsewhere_is_unavailable_without_refresh() {
        let h = harness().await;
        connect(&h).await;
        h.leases.refuse.store(true, Ordering::SeqCst);
        assert_eq!(token(&h).await.unwrap_err(), GrantError::Unavailable);
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn lease_is_released_after_every_refresh() {
        let h = harness().await;
        connect(&h).await;
        token(&h).await.unwrap();
        h.sso.refresh_plan.lock().unwrap().fail = Some(GrantError::Unavailable);
        h.clock.advance(Duration::from_secs(1300));
        let _ = token(&h).await;
        assert_eq!(
            h.leases.acquired.load(Ordering::SeqCst),
            h.leases.released.load(Ordering::SeqCst)
        );
        assert!(h.leases.held.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn access_token_never_written_to_store() {
        let h = harness().await;
        connect(&h).await;
        let t = token(&h).await.unwrap();
        let secret = t.token.expose_secret().to_owned();
        // Every table, rendered as text: the token must be in none of them.
        let tables: Vec<String> = sqlx::query_scalar(
            "SELECT table_name::TEXT FROM information_schema.tables WHERE table_schema = 'public'",
        )
        .fetch_all(h.db.pool())
        .await
        .unwrap();
        assert!(tables.len() > 10, "the check must see the schema");
        for table in tables {
            // The names come from the catalog, not from input.
            let dump: Option<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
                "SELECT string_agg(t::TEXT, ' ') FROM \"{table}\" t"
            )))
            .fetch_one(h.db.pool())
            .await
            .unwrap();
            assert!(
                !dump.unwrap_or_default().contains(&secret),
                "access token found in {table}"
            );
        }
    }
}
