//! Account use cases: login, logout, profile and the delivery test. Knows no Discord, Redis, HTTP
//! or SQLite types; everything arrives through ports.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, Clock, CommandAdmission, DeliveryFailure, DirectMessage, DiscordUserId,
    EveCharacterId, NotificationPermission, NotificationPolicy, NotificationSink, OneTimeStore,
    PortError, UnixMillis, UserDataEraser, WorkspaceId,
};
use secrecy::{ExposeSecret, SecretString};
use serde::{Deserialize, Serialize};
use url::Url;

use crate::{
    AccountStore, AccountsError, AccountsStoreError, DeliveryFailureCode, DeliveryState,
    IdentityProvider, LinkResult, LinkedCharacter, LoginSecrets, RateLimiter, TestClaim,
};

/// Least time between two test messages to one user.
pub const TEST_COOLDOWN: Duration = Duration::from_secs(60);

/// Longest `state` accepted from a callback; ours are 43 characters.
const MAX_STATE_LEN: usize = 128;

#[derive(Debug, Clone)]
pub struct AccountsConfig {
    /// How long a login link stays valid.
    pub state_ttl: Duration,
    pub rate_limit_per_minute: u32,
    /// The ESI scopes the login asks for (empty means identity only); shown to the user.
    pub scopes: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LinkOutcome {
    pub user: DiscordUserId,
    pub character_id: EveCharacterId,
    pub name: String,
    pub newly_linked: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Profile {
    pub user: DiscordUserId,
    pub character: Option<LinkedCharacter>,
    pub delivery: DeliveryState,
    pub consent_at: Option<UnixMillis>,
    pub active_alerts: u32,
    pub member_since: Option<UnixMillis>,
}

/// The owner's view of a workspace. Only ever built for the actor's own workspace.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WorkspaceView {
    pub id: WorkspaceId,
    pub created_at: UnixMillis,
    pub characters: Vec<LinkedCharacter>,
    /// The attached Discord user, if Discord is connected.
    pub discord_user: Option<DiscordUserId>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TestOutcome {
    Delivered,
    /// A permanent failure: do not contact the user again until they run the test.
    NeedsAttention(DeliveryFailureCode),
    /// A temporary failure: nothing about the user's state was learned.
    TransientFailure,
}

/// What `begin_login` keeps in the one-time store, bound to the Discord user.
#[derive(Serialize, Deserialize)]
struct PendingLogin {
    user: u64,
    verifier: String,
}

pub struct AccountsService {
    store: Arc<dyn AccountStore>,
    one_time: Arc<dyn OneTimeStore>,
    identity: Arc<dyn IdentityProvider>,
    secrets: Arc<dyn LoginSecrets>,
    sink: Arc<dyn NotificationSink>,
    alerts: Arc<dyn ActiveAlertCount>,
    erasers: Vec<Arc<dyn UserDataEraser>>,
    clock: Arc<dyn Clock>,
    config: AccountsConfig,
    limiter: RateLimiter,
}

fn login_key(state: &str) -> String {
    format!("login:{state}")
}

fn store_err(error: AccountsStoreError) -> AccountsError {
    match error {
        AccountsStoreError::Conflict => AccountsError::CharacterOwnedByAnotherUser,
        AccountsStoreError::Storage(message) => AccountsError::Store(message),
    }
}

fn port_err(error: kernel::PortError) -> AccountsError {
    AccountsError::Store(error.message)
}

impl AccountsService {
    #[allow(clippy::too_many_arguments)]
    #[must_use]
    pub fn new(
        store: Arc<dyn AccountStore>,
        one_time: Arc<dyn OneTimeStore>,
        identity: Arc<dyn IdentityProvider>,
        secrets: Arc<dyn LoginSecrets>,
        sink: Arc<dyn NotificationSink>,
        alerts: Arc<dyn ActiveAlertCount>,
        erasers: Vec<Arc<dyn UserDataEraser>>,
        clock: Arc<dyn Clock>,
        config: AccountsConfig,
    ) -> Self {
        Self {
            limiter: RateLimiter::new(config.rate_limit_per_minute),
            store,
            one_time,
            identity,
            secrets,
            sink,
            alerts,
            erasers,
            clock,
            config,
        }
    }

    /// The scopes the login link requests, for the message shown to the user.
    #[must_use]
    pub fn requested_scopes(&self) -> &[String] {
        &self.config.scopes
    }

    /// How long a login link stays valid.
    #[must_use]
    pub fn login_ttl(&self) -> Duration {
        self.config.state_ttl
    }

    /// Counts one command invocation against the per-user limit. The Discord commands call this
    /// once, first, so prompts and button listeners are covered; the use-case methods below do
    /// not count again.
    pub fn admit_command(&self, user: DiscordUserId) -> Result<(), AccountsError> {
        if self.limiter.allow(user, self.clock.now()) {
            Ok(())
        } else {
            Err(AccountsError::RateLimited)
        }
    }

    /// Starts a login: returns the EVE URL for this user. The state and PKCE verifier are kept
    /// for `state_ttl`, bound to `user`, and can be read once.
    pub async fn begin_login(&self, user: DiscordUserId) -> Result<Url, AccountsError> {
        let state = self.secrets.state()?;
        let (verifier, challenge) = self.secrets.pkce()?;
        let url = self.identity.authorize_url(&state, &challenge).await?;
        let pending = serde_json::to_string(&PendingLogin {
            user: user.get(),
            verifier: verifier.expose_secret().to_owned(),
        })
        .map_err(|e| AccountsError::Store(e.to_string()))?;
        let stored = self
            .one_time
            .put(&login_key(&state), &pending, self.config.state_ttl)
            .await
            .map_err(port_err)?;
        if !stored {
            return Err(AccountsError::Store("login state collision".into()));
        }
        Ok(url)
    }

    /// Finishes a login from the OAuth callback. The state is consumed first, so a replay, an
    /// unknown or an expired state never reaches EVE.
    pub async fn complete_login(
        &self,
        state: &str,
        code: &str,
    ) -> Result<LinkOutcome, AccountsError> {
        if state.is_empty() || state.len() > MAX_STATE_LEN {
            return Err(AccountsError::InvalidOrExpiredLogin);
        }
        let raw = self
            .one_time
            .take(&login_key(state))
            .await
            .map_err(port_err)?
            .ok_or(AccountsError::InvalidOrExpiredLogin)?;
        let pending: PendingLogin = serde_json::from_str(&raw).map_err(|_| {
            tracing::warn!("stored login state could not be read");
            AccountsError::InvalidOrExpiredLogin
        })?;
        let user = DiscordUserId::new(pending.user);
        let verifier = SecretString::from(pending.verifier);
        let claim = self.identity.exchange(code, &verifier).await?;
        let result = self
            .store
            .link_character(user, claim.character_id, &claim.name, self.clock.now())
            .await
            .map_err(store_err)?;
        Ok(LinkOutcome {
            user,
            character_id: claim.character_id,
            name: claim.name,
            newly_linked: result == LinkResult::Linked,
        })
    }

    /// Burns a login state without using it (the user cancelled or the callback was incomplete).
    pub async fn cancel_login(&self, state: &str) {
        if state.is_empty() || state.len() > MAX_STATE_LEN {
            return;
        }
        if let Err(error) = self.one_time.take(&login_key(state)).await {
            tracing::warn!(category = ?error.category, "could not discard login state");
        }
    }

    /// Deletes everything stored about `user` (ADR 0025): every module's data through its
    /// eraser, then the account itself, then the erasers again to catch rows created meanwhile.
    /// Returns the rows removed. Every step is idempotent, so after an error the user can repeat
    /// the command; the account row goes last, so a failed first pass leaves it in place.
    pub async fn delete_account(&self, user: DiscordUserId) -> Result<u64, AccountsError> {
        let mut removed = self.erase_everywhere(user).await?;
        removed += self.store.delete_user(user).await.map_err(store_err)?;
        removed += self.erase_everywhere(user).await?;
        tracing::info!(rows = removed, "account deleted");
        Ok(removed)
    }

    async fn erase_everywhere(&self, user: DiscordUserId) -> Result<u64, AccountsError> {
        let mut removed = 0;
        for eraser in &self.erasers {
            removed += eraser.erase_user(user).await.map_err(|error| {
                tracing::warn!(
                    module = eraser.module(),
                    category = ?error.category,
                    "user data erase failed"
                );
                AccountsError::Store("user data erase failed".into())
            })?;
        }
        Ok(removed)
    }

    /// The workspace a Discord interaction acts for, created on first use (ADR 0028). The
    /// Discord user ID comes from the interaction, never from user input.
    pub async fn discord_actor(&self, user: DiscordUserId) -> Result<WorkspaceId, AccountsError> {
        self.store
            .ensure_discord_workspace(user, self.clock.now())
            .await
            .map_err(store_err)
    }

    /// The `requested` workspace as seen by `actor`. A workspace other than the actor's own is
    /// refused with the same `NotFound` as one that does not exist, so its existence is not
    /// revealed.
    pub async fn workspace_view(
        &self,
        actor: &WorkspaceId,
        requested: &WorkspaceId,
    ) -> Result<WorkspaceView, AccountsError> {
        if actor != requested {
            return Err(AccountsError::NotFound);
        }
        let record = self
            .store
            .workspace(requested)
            .await
            .map_err(store_err)?
            .ok_or(AccountsError::NotFound)?;
        let characters = self
            .store
            .workspace_characters(requested)
            .await
            .map_err(store_err)?;
        Ok(WorkspaceView {
            id: record.id,
            created_at: record.created_at,
            characters,
            discord_user: record.discord_user,
        })
    }

    /// Unlinks every character. Consent and delivery state stay; no credentials exist to revoke.
    pub async fn logout(&self, user: DiscordUserId) -> Result<u32, AccountsError> {
        self.store.unlink_all(user).await.map_err(store_err)
    }

    pub async fn profile(&self, user: DiscordUserId) -> Result<Profile, AccountsError> {
        let characters = self.store.characters(user).await.map_err(store_err)?;
        let record = self.store.user(user).await.map_err(store_err)?;
        let active_alerts = match self.alerts.active_alerts(user).await {
            Ok(count) => count,
            Err(error) => {
                tracing::warn!(category = ?error.category, "alert count unavailable for profile");
                0
            }
        };
        let character = characters
            .iter()
            .find(|c| c.is_primary)
            .or(characters.first())
            .cloned();
        Ok(Profile {
            user,
            character,
            delivery: record
                .as_ref()
                .map_or(DeliveryState::Unknown, |r| r.delivery),
            consent_at: record.as_ref().and_then(|r| r.consent_at),
            active_alerts,
            member_since: record.map(|r| r.created_at),
        })
    }

    /// Sends one test message after the user confirmed consent, and records what happened.
    /// Permanent failures set "needs attention" and are never retried here.
    pub async fn send_test_notification(
        &self,
        user: DiscordUserId,
        consent: bool,
    ) -> Result<TestOutcome, AccountsError> {
        if !consent {
            return Err(AccountsError::ConsentRequired);
        }
        let now = self.clock.now();
        // Check and stamp the cooldown in one transaction before sending, so concurrent
        // confirmations cannot both pass, and a crash or a failure still counts.
        match self
            .store
            .claim_test_slot(user, now, TEST_COOLDOWN)
            .await
            .map_err(store_err)?
        {
            TestClaim::Claimed => {}
            TestClaim::TooSoon { retry_in } => return Err(AccountsError::TestTooSoon { retry_in }),
        }
        self.store
            .record_consent(user, now)
            .await
            .map_err(store_err)?;
        let message = DirectMessage {
            nonce: None, actions: Vec::new(),
            title: "EVE Companion test message".into(),
            body: "Private notifications from EVE Companion are working. You will get alert messages here.".into(),
        };
        match self.sink.send_direct(user, &message).await {
            Ok(()) => {
                self.store
                    .record_delivery(user, DeliveryState::Ok, now)
                    .await
                    .map_err(store_err)?;
                Ok(TestOutcome::Delivered)
            }
            Err(failure) if failure.is_permanent() => {
                let code = match failure {
                    DeliveryFailure::AppUninstalled => DeliveryFailureCode::AppUninstalled,
                    DeliveryFailure::Blocked => DeliveryFailureCode::Blocked,
                    _ => DeliveryFailureCode::Other,
                };
                self.store
                    .record_delivery(user, DeliveryState::NeedsAttention(code), now)
                    .await
                    .map_err(store_err)?;
                Ok(TestOutcome::NeedsAttention(code))
            }
            Err(_) => Ok(TestOutcome::TransientFailure),
        }
    }
}

impl AccountsService {
    /// Whether `user` may be sent notifications now: consent given and no permanent delivery
    /// failure recorded (design section 10).
    pub async fn notification_permission(
        &self,
        user: DiscordUserId,
    ) -> Result<NotificationPermission, AccountsError> {
        let record = self.store.user(user).await.map_err(store_err)?;
        Ok(match record {
            Some(r) if r.consent_at.is_some() => match r.delivery {
                DeliveryState::NeedsAttention(_) => NotificationPermission::Blocked,
                DeliveryState::Ok | DeliveryState::Unknown => NotificationPermission::Allowed,
            },
            _ => NotificationPermission::NoConsent,
        })
    }
}

impl NotificationPolicy for AccountsService {
    fn block(
        &self,
        user: DiscordUserId,
        reason: kernel::DeliveryBlock,
        at: UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>> {
        let code = match reason {
            kernel::DeliveryBlock::Uninstalled => DeliveryFailureCode::AppUninstalled,
            kernel::DeliveryBlock::Blocked => DeliveryFailureCode::Blocked,
            kernel::DeliveryBlock::Other => DeliveryFailureCode::Other,
        };
        Box::pin(async move {
            self.store
                .record_delivery(user, DeliveryState::NeedsAttention(code), at)
                .await
                .map_err(store_err)
                .map_err(|e| PortError::new(e.category(), e.to_string()))
        })
    }
    fn permission(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>> {
        Box::pin(async move {
            self.notification_permission(user)
                .await
                .map_err(|e| PortError::new(e.category(), e.to_string()))
        })
    }
}

/// Every module's commands share the accounts command limit.
impl CommandAdmission for AccountsService {
    fn admit(&self, user: DiscordUserId) -> bool {
        self.admit_command(user).is_ok()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::*;
    use crate::{AccountStore, DeliveryFailureCode, DeliveryState};
    use kernel::{DeliveryFailure, DiscordUserId, ErrorCategory, EveCharacterId, UnixMillis};
    use std::time::Duration;

    fn u(n: u64) -> DiscordUserId {
        DiscordUserId::new(n)
    }

    fn state_of(url: &url::Url) -> String {
        url.query_pairs()
            .find(|(k, _)| k == "state")
            .unwrap()
            .1
            .into_owned()
    }

    #[tokio::test]
    async fn begin_login_stores_bound_state_with_ttl_and_returns_url() {
        let h = harness().await;
        let url = h.svc.begin_login(u(42)).await.unwrap();
        let state = state_of(&url);
        let entries = h.one_time.entries.lock().unwrap();
        let (value, ttl) = entries.get(&format!("login:{state}")).unwrap();
        assert_eq!(*ttl, Duration::from_secs(600));
        let v: serde_json::Value = serde_json::from_str(value).unwrap();
        assert_eq!(v["user"], 42);
        assert!(v["verifier"].as_str().unwrap().starts_with("verifier-"));
        assert!(url.as_str().contains("code_challenge=challenge-"));
    }

    #[tokio::test]
    async fn complete_login_links_character_for_the_state_user() {
        let h = harness().await;
        let state = state_of(&h.svc.begin_login(u(42)).await.unwrap());
        let out = h.svc.complete_login(&state, "code").await.unwrap();
        assert_eq!(out.user, u(42));
        assert_eq!(out.character_id, EveCharacterId::new(2_112_625_428));
        assert_eq!(out.name, "Test Pilot");
        assert!(out.newly_linked);
        assert_eq!(h.store.characters(u(42)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    async fn notification_block_replay_cannot_override_newer_test() {
        let h = harness().await;
        h.store.record_consent(u(7), UnixMillis(1)).await.unwrap();
        h.svc
            .block(u(7), kernel::DeliveryBlock::Uninstalled, UnixMillis(2))
            .await
            .unwrap();
        assert_eq!(
            h.svc.notification_permission(u(7)).await.unwrap(),
            NotificationPermission::Blocked
        );
        h.store
            .record_delivery(u(7), DeliveryState::Ok, UnixMillis(3))
            .await
            .unwrap();
        h.svc
            .block(u(7), kernel::DeliveryBlock::Uninstalled, UnixMillis(2))
            .await
            .unwrap();
        assert_eq!(
            h.svc.notification_permission(u(7)).await.unwrap(),
            NotificationPermission::Allowed
        );
    }
    #[tokio::test]
    async fn notification_permission_needs_consent_and_no_permanent_failure() {
        let h = harness().await;
        assert_eq!(
            h.svc.notification_permission(u(7)).await.unwrap(),
            NotificationPermission::NoConsent
        );
        h.store.record_consent(u(7), UnixMillis(1)).await.unwrap();
        assert_eq!(
            h.svc.notification_permission(u(7)).await.unwrap(),
            NotificationPermission::Allowed
        );
        h.store
            .record_delivery(
                u(7),
                DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked),
                UnixMillis(2),
            )
            .await
            .unwrap();
        let port: &dyn NotificationPolicy = h.svc.as_ref();
        assert_eq!(
            port.permission(u(7)).await.unwrap(),
            NotificationPermission::Blocked
        );
        h.store
            .record_delivery(u(7), DeliveryState::Ok, UnixMillis(3))
            .await
            .unwrap();
        assert_eq!(
            port.permission(u(7)).await.unwrap(),
            NotificationPermission::Allowed
        );
    }

    #[tokio::test]
    async fn command_admission_shares_the_accounts_limit() {
        let h = harness_with_limit(2).await;
        let gate: &dyn CommandAdmission = h.svc.as_ref();
        assert!(gate.admit(u(1)));
        assert!(h.svc.admit_command(u(1)).is_ok());
        assert!(!gate.admit(u(1)));
    }

    #[tokio::test]
    async fn login_ttl_reports_the_configured_lifetime() {
        let h = harness().await;
        assert_eq!(h.svc.login_ttl(), Duration::from_secs(600));
    }

    #[tokio::test]
    async fn cancel_login_burns_the_state() {
        let h = harness().await;
        let state = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.cancel_login(&state).await;
        assert_eq!(
            h.svc.complete_login(&state, "code").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    async fn state_is_single_use() {
        let h = harness().await;
        let state = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&state, "code").await.unwrap();
        assert_eq!(
            h.svc.complete_login(&state, "code").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 1);
    }

    #[tokio::test]
    async fn unknown_state_never_calls_identity() {
        let h = harness().await;
        assert_eq!(
            h.svc.complete_login("nope", "code").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    async fn corrupt_stored_state_is_refused_without_calling_identity() {
        let h = harness().await;
        h.one_time
            .put("login:bad", "{not json", Duration::from_secs(5))
            .await
            .unwrap();
        assert_eq!(
            h.svc.complete_login("bad", "code").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    async fn state_for_user_a_never_links_to_user_b() {
        let h = harness().await;
        let state_a = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        let _state_b = state_of(&h.svc.begin_login(u(2)).await.unwrap());
        h.svc.complete_login(&state_a, "code").await.unwrap();
        assert_eq!(h.store.characters(u(1)).await.unwrap().len(), 1);
        assert!(h.store.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    async fn character_owned_by_another_user_is_refused_and_not_overwritten() {
        let h = harness().await;
        let a = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&a, "c").await.unwrap();
        let b = state_of(&h.svc.begin_login(u(2)).await.unwrap());
        assert_eq!(
            h.svc.complete_login(&b, "c").await.unwrap_err(),
            AccountsError::CharacterOwnedByAnotherUser
        );
        assert_eq!(h.store.characters(u(1)).await.unwrap().len(), 1);
        assert!(h.store.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    async fn relink_same_character_reports_not_new() {
        let h = harness().await;
        for expect_new in [true, false] {
            let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
            assert_eq!(
                h.svc.complete_login(&s, "c").await.unwrap().newly_linked,
                expect_new
            );
        }
    }

    #[tokio::test]
    async fn identity_failure_after_state_consumed_requires_new_login() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.identity
            .set(Err(AccountsError::Identity(ErrorCategory::TransientInfra)));
        assert_eq!(
            h.svc.complete_login(&s, "c").await.unwrap_err(),
            AccountsError::Identity(ErrorCategory::TransientInfra)
        );
        h.identity.set(Ok(crate::IdentityClaim {
            character_id: EveCharacterId::new(5),
            name: "X".into(),
        }));
        assert_eq!(
            h.svc.complete_login(&s, "c").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
    }

    #[tokio::test]
    async fn logout_unlinks_reports_count_and_is_idempotent() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        assert_eq!(h.svc.logout(u(1)).await.unwrap(), 1);
        assert_eq!(h.svc.logout(u(1)).await.unwrap(), 0);
        assert!(h.store.characters(u(1)).await.unwrap().is_empty());
    }

    /// P01 boundary (personal-first plan): two Discord users whose linked characters share a
    /// name; the second asks for the first's workspace and learns nothing, not even that it
    /// exists.
    #[tokio::test]
    async fn another_actors_workspace_is_indistinguishable_from_a_missing_one() {
        let h = harness().await;
        h.store
            .link_character(u(1), EveCharacterId::new(9001), "Same Name", UnixMillis(1))
            .await
            .unwrap();
        let first = h.svc.discord_actor(u(1)).await.unwrap();
        let second = h.svc.discord_actor(u(2)).await.unwrap();
        assert_ne!(first, second);

        let foreign = h.svc.workspace_view(&second, &first).await.unwrap_err();
        let missing: kernel::WorkspaceId = "0123456789abcdef0123456789abcdef".parse().unwrap();
        let absent = h.svc.workspace_view(&second, &missing).await.unwrap_err();
        assert_eq!(foreign, AccountsError::NotFound);
        assert_eq!(foreign, absent);
        assert_eq!(foreign.user_message(), absent.user_message());

        let own = h.svc.workspace_view(&first, &first).await.unwrap();
        assert_eq!(own.id, first);
        assert_eq!(own.characters.len(), 1);
        assert_eq!(own.characters[0].name, "Same Name");
        assert_eq!(own.discord_user, Some(u(1)));
        let empty = h.svc.workspace_view(&second, &second).await.unwrap();
        assert!(empty.characters.is_empty());
    }

    #[tokio::test]
    async fn discord_actor_is_created_once_and_reused() {
        let h = harness().await;
        let a = h.svc.discord_actor(u(5)).await.unwrap();
        h.clock.advance(Duration::from_secs(60));
        assert_eq!(h.svc.discord_actor(u(5)).await.unwrap(), a);
        let view = h.svc.workspace_view(&a, &a).await.unwrap();
        assert_eq!(view.created_at, UnixMillis(START_MS));
    }

    #[tokio::test]
    async fn deleted_account_workspace_is_gone_and_a_new_one_is_not_the_old_one() {
        let h = harness().await;
        let old = h.svc.discord_actor(u(5)).await.unwrap();
        h.svc.delete_account(u(5)).await.unwrap();
        assert_eq!(
            h.svc.workspace_view(&old, &old).await.unwrap_err(),
            AccountsError::NotFound
        );
        let fresh = h.svc.discord_actor(u(5)).await.unwrap();
        assert_ne!(fresh, old);
    }

    #[tokio::test]
    async fn delete_account_runs_erasers_before_and_after_own_rows() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        h.store.record_consent(u(1), UnixMillis(1)).await.unwrap();
        h.store.record_consent(u(2), UnixMillis(1)).await.unwrap();
        h.eraser.set_rows(5);
        // 1 character + 1 user row + 5 rows from the first eraser run + 5 from the second.
        assert_eq!(h.svc.delete_account(u(1)).await.unwrap(), 12);
        assert_eq!(h.eraser.calls(), vec![(1, true), (1, false)]);
        assert!(h.store.user(u(1)).await.unwrap().is_none());
        assert!(h.store.characters(u(1)).await.unwrap().is_empty());
        assert!(h.store.user(u(2)).await.unwrap().is_some());
    }

    #[tokio::test]
    async fn delete_account_keeps_account_when_an_eraser_fails() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        h.eraser.fail_next(1);
        let err = h.svc.delete_account(u(1)).await.unwrap_err();
        assert_eq!(err.category(), ErrorCategory::TransientInfra);
        assert!(
            !err.to_string().contains("eraser down"),
            "no internals: {err}"
        );
        assert!(h.store.user(u(1)).await.unwrap().is_some());
        assert_eq!(h.store.characters(u(1)).await.unwrap().len(), 1);
    }

    #[tokio::test]
    async fn repeating_delete_after_a_failure_finishes() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        // The second run fails after the account rows are gone: the account is deleted but the
        // command reports failure, and a repeat succeeds.
        h.eraser.fail_on_call(2);
        assert!(h.svc.delete_account(u(1)).await.is_err());
        assert!(h.store.user(u(1)).await.unwrap().is_none());
        h.svc.delete_account(u(1)).await.unwrap();
        assert_eq!(h.eraser.calls().len(), 4);
    }

    #[tokio::test]
    async fn profile_for_unknown_user_is_empty_not_error() {
        let h = harness().await;
        let p = h.svc.profile(u(9)).await.unwrap();
        assert_eq!(p.character, None);
        assert_eq!(p.delivery, DeliveryState::Unknown);
        assert_eq!(
            (p.consent_at, p.member_since, p.active_alerts),
            (None, None, 0)
        );
    }

    #[tokio::test]
    async fn profile_shows_character_and_alert_count() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        *h.alerts.0.lock().unwrap() = Ok(3);
        let p = h.svc.profile(u(1)).await.unwrap();
        assert_eq!(p.character.unwrap().name, "Test Pilot");
        assert_eq!(p.active_alerts, 3);
        assert_eq!(p.member_since, Some(UnixMillis(START_MS)));
    }

    #[tokio::test]
    async fn profile_survives_alert_count_failure() {
        let h = harness().await;
        *h.alerts.0.lock().unwrap() = Err(());
        assert_eq!(h.svc.profile(u(1)).await.unwrap().active_alerts, 0);
    }

    #[tokio::test]
    async fn test_notification_requires_consent_flag() {
        let h = harness().await;
        assert_eq!(
            h.svc.send_test_notification(u(1), false).await.unwrap_err(),
            AccountsError::ConsentRequired
        );
        assert_eq!(h.sink.calls(), 0);
        assert!(
            h.store.user(u(1)).await.unwrap().is_none()
                || h.store
                    .user(u(1))
                    .await
                    .unwrap()
                    .unwrap()
                    .consent_at
                    .is_none()
        );
    }

    #[tokio::test]
    async fn delivered_sets_ok_and_records_consent() {
        let h = harness().await;
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::Delivered
        );
        let user = h.store.user(u(1)).await.unwrap().unwrap();
        assert_eq!(user.delivery, DeliveryState::Ok);
        assert_eq!(user.consent_at, Some(UnixMillis(START_MS)));
        assert_eq!(user.last_test_at, Some(UnixMillis(START_MS)));
    }

    #[tokio::test]
    async fn app_uninstalled_sets_needs_attention_and_is_not_retried() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::AppUninstalled));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::NeedsAttention(DeliveryFailureCode::AppUninstalled)
        );
        assert_eq!(h.sink.calls(), 1);
        assert_eq!(
            h.store.user(u(1)).await.unwrap().unwrap().delivery,
            DeliveryState::NeedsAttention(DeliveryFailureCode::AppUninstalled)
        );
    }

    #[tokio::test]
    async fn blocked_sets_needs_attention() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Blocked));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::NeedsAttention(DeliveryFailureCode::Blocked)
        );
    }

    #[tokio::test]
    async fn other_permanent_failure_sets_needs_attention_other() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Permanent("x".into())));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::NeedsAttention(DeliveryFailureCode::Other)
        );
    }

    #[tokio::test]
    async fn transient_failure_changes_no_state() {
        let h = harness().await;
        h.svc.send_test_notification(u(1), true).await.unwrap();
        h.clock.advance(TEST_COOLDOWN + Duration::from_secs(1));
        h.sink.set(Err(DeliveryFailure::Transient("net".into())));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::TransientFailure
        );
        assert_eq!(
            h.store.user(u(1)).await.unwrap().unwrap().delivery,
            DeliveryState::Ok
        );
        h.sink
            .set(Err(DeliveryFailure::RateLimited { retry_after: None }));
        h.clock.advance(TEST_COOLDOWN + Duration::from_secs(1));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::TransientFailure
        );
        assert_eq!(
            h.store.user(u(1)).await.unwrap().unwrap().delivery,
            DeliveryState::Ok
        );
    }

    #[tokio::test]
    async fn second_test_within_60s_is_refused_without_calling_sink() {
        let h = harness().await;
        h.svc.send_test_notification(u(1), true).await.unwrap();
        h.clock.advance(Duration::from_secs(20));
        let err = h.svc.send_test_notification(u(1), true).await.unwrap_err();
        assert_eq!(
            err,
            AccountsError::TestTooSoon {
                retry_in: Duration::from_secs(40)
            }
        );
        assert_eq!(h.sink.calls(), 1);
        h.clock.advance(Duration::from_secs(40));
        h.svc.send_test_notification(u(1), true).await.unwrap();
        assert_eq!(h.sink.calls(), 2);
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 4)]
    async fn concurrent_confirmations_send_only_one_message() {
        let h = std::sync::Arc::new(harness().await);
        let mut tasks = Vec::new();
        for _ in 0..8 {
            let h = h.clone();
            tasks.push(tokio::spawn(async move {
                h.svc.send_test_notification(u(1), true).await
            }));
        }
        let mut delivered = 0;
        for t in tasks {
            match t.await.unwrap() {
                Ok(_) => delivered += 1,
                Err(e) => assert!(matches!(e, AccountsError::TestTooSoon { .. }), "{e:?}"),
            }
        }
        assert_eq!(delivered, 1);
        assert_eq!(h.sink.calls(), 1);
    }

    #[tokio::test]
    async fn failed_test_still_counts_toward_the_cooldown() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Blocked));
        h.svc.send_test_notification(u(1), true).await.unwrap();
        assert!(matches!(
            h.svc.send_test_notification(u(1), true).await.unwrap_err(),
            AccountsError::TestTooSoon { .. }
        ));
        assert_eq!(h.sink.calls(), 1);
    }

    #[tokio::test]
    async fn successful_test_after_needs_attention_clears_it() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Blocked));
        h.svc.send_test_notification(u(1), true).await.unwrap();
        h.clock.advance(TEST_COOLDOWN);
        h.sink.set(Ok(()));
        h.svc.send_test_notification(u(1), true).await.unwrap();
        assert_eq!(
            h.store.user(u(1)).await.unwrap().unwrap().delivery,
            DeliveryState::Ok
        );
    }

    #[tokio::test]
    async fn commands_are_rate_limited_per_user() {
        let h = harness_with_limit(2).await;
        h.svc.admit_command(u(1)).unwrap();
        h.svc.admit_command(u(1)).unwrap();
        assert_eq!(
            h.svc.admit_command(u(1)).unwrap_err(),
            AccountsError::RateLimited
        );
        h.svc.admit_command(u(2)).unwrap();
        h.clock.advance(Duration::from_secs(60));
        h.svc.admit_command(u(1)).unwrap();
    }

    #[tokio::test]
    async fn use_case_methods_do_not_count_again_after_admission() {
        let h = harness_with_limit(1).await;
        h.svc.admit_command(u(1)).unwrap();
        // One command invocation uses one unit of budget, however many calls it makes.
        h.svc.profile(u(1)).await.unwrap();
        h.svc.begin_login(u(1)).await.unwrap();
        h.svc.logout(u(1)).await.unwrap();
        h.svc.send_test_notification(u(1), true).await.unwrap();
        assert_eq!(
            h.svc.admit_command(u(1)).unwrap_err(),
            AccountsError::RateLimited
        );
    }

    #[test]
    fn user_messages_contain_no_long_digit_runs_and_no_internal_text() {
        let all = [
            AccountsError::RateLimited,
            AccountsError::InvalidOrExpiredLogin,
            AccountsError::CharacterOwnedByAnotherUser,
            AccountsError::ConsentRequired,
            AccountsError::TestTooSoon {
                retry_in: Duration::from_secs(40),
            },
            AccountsError::Identity(ErrorCategory::Authentication),
            AccountsError::Identity(ErrorCategory::TransientInfra),
            AccountsError::Store("SQLITE_BUSY at 1234567".into()),
        ];
        for e in all {
            let m = e.user_message();
            assert!(
                !m.contains("Store") && !m.contains("SQLITE") && !m.contains("Identity("),
                "{m}"
            );
            let mut run = 0;
            for ch in m.chars() {
                run = if ch.is_ascii_digit() { run + 1 } else { 0 };
                assert!(run < 6, "long digit run in {m}");
            }
            assert!(!m.is_empty());
        }
    }
}
