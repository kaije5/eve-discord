//! Account use cases: login, logout, profile and the delivery test. Knows no Discord, Redis, HTTP
//! or PostgreSQL types; everything arrives through ports.

use std::net::IpAddr;
use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    ActiveAlertCount, CharacterRemovalListener, Clock, CommandAdmission, DeliveryFailure,
    DirectMessage, DiscordUserId, EveCharacterId, GrantCallback, GrantConsole,
    NotificationPermission, NotificationPolicy, NotificationSink, OneTimeStore, PortError,
    SessionRecord, SessionStore, StockConsole, TripConsole, UnixMillis, UserDataEraser,
    WindowCounter, WorkspaceDataEraser, WorkspaceId,
};
use secrecy::{ExposeSecret, SecretString};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use url::Url;

use crate::client_address::rate_limit_key;
use crate::{
    AccountStore, AccountsError, AccountsStoreError, DeliveryFailureCode, DeliveryState,
    IdentityProvider, LinkResult, LinkedCharacter, LoginSecrets, RateLimiter, TestClaim,
    WebSignInOutcome,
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
    /// Absolute lifetime of a browser session; use does not extend it (ADR 0028).
    pub session_ttl: Duration,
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

/// What the dashboard shows beyond the workspace itself. Only ever built for the actor's own
/// workspace.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DashboardView {
    /// `None` when no Discord user is attached to the workspace.
    pub discord: Option<DiscordStatus>,
}

/// The Discord side of a workspace: notification consent, delivery health and alert count.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DiscordStatus {
    pub consent_at: Option<UnixMillis>,
    pub delivery: DeliveryState,
    /// `None` when the alert module could not be asked: shown as unknown, never as zero.
    pub active_alerts: Option<u32>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TestOutcome {
    Delivered,
    /// A permanent failure: do not contact the user again until they run the test.
    NeedsAttention(DeliveryFailureCode),
    /// A temporary failure: nothing about the user's state was learned.
    TransientFailure,
}

/// Longest session token or login binding accepted; ours are 43 characters.
const MAX_TOKEN_LEN: usize = 128;

/// Browser sign-in starts allowed per minute across all visitors, on top of the per-address limit
/// of [`AccountsService::with_sign_in_limit`]. Requests of unknown origin, and every request when
/// no proxy is trusted behind which visitors differ, are only held back by this bucket: a flood
/// can delay sign-ins for a minute, but cannot fill the state store.
const WEB_LOGIN_STARTS_PER_MINUTE: u32 = 60;

/// Where a browser lands when no safe return target was given.
const DEFAULT_RETURN: &str = "/app/";

/// What `begin_web_login` keeps in the one-time store, bound to the initiating browser.
#[derive(Serialize, Deserialize)]
struct PendingWebLogin {
    verifier: String,
    /// Digest of the binding value the browser holds in a cookie.
    binding_digest: String,
    return_to: String,
}

/// The start of a browser sign-in. `Debug` is safe: `SecretString` redacts itself.
#[derive(Debug)]
pub struct WebLoginStart {
    /// Where to send the browser: the EVE authorization page.
    pub url: Url,
    /// Unpredictable value for a short-lived cookie on the initiating browser. The callback
    /// must present it, so a link started elsewhere cannot be completed here.
    pub binding: SecretString,
}

/// What the shared OAuth callback finished.
#[derive(Debug)]
pub enum CallbackOutcome {
    /// A Discord login: a character was linked to the Discord user.
    Linked(LinkOutcome),
    /// A browser sign-in: a session was opened.
    SignedIn(WebSession),
}

/// A signed-in browser. `Debug` is safe: `SecretString` redacts itself.
#[derive(Debug)]
pub struct WebSession {
    /// The cookie value. Only its digest is stored.
    pub token: SecretString,
    pub workspace: WorkspaceId,
    pub expires_at: UnixMillis,
    /// A local path under `/app`, never anything else.
    pub return_to: String,
    pub outcome: WebSignInOutcome,
}

/// What `begin_login` keeps in the one-time store, bound to the Discord user.
#[derive(Serialize, Deserialize)]
struct PendingLogin {
    user: u64,
    verifier: String,
}

/// What accounts hands to the grants module and tells it (ADR 0029). Absent unless
/// [`AccountsService::with_grants`] was called.
struct GrantHooks {
    console: Arc<dyn GrantConsole>,
    callback: Arc<dyn GrantCallback>,
    listeners: Vec<Arc<dyn CharacterRemovalListener>>,
    erasers: Vec<Arc<dyn WorkspaceDataEraser>>,
}

/// Modules that keep per-workspace data without holding credentials (inventory). They are told
/// about removals and erased with the workspace whether or not grants are on.
#[derive(Default)]
struct WorkspaceModules {
    listeners: Vec<Arc<dyn CharacterRemovalListener>>,
    erasers: Vec<Arc<dyn WorkspaceDataEraser>>,
}

pub struct AccountsService {
    grants: Option<GrantHooks>,
    stock: Option<Arc<dyn StockConsole>>,
    obligations: Option<Arc<dyn kernel::ObligationsConsole>>,
    trips: Option<Arc<dyn TripConsole>>,
    finance: Option<Arc<dyn kernel::FinanceConsole>>,
    today: Option<Arc<dyn kernel::TodayConsole>>,
    industry: Option<Arc<dyn kernel::IndustryConsole>>,
    colonies: Option<Arc<dyn kernel::ColoniesConsole>>,
    planning: Option<Arc<dyn kernel::PlanningConsole>>,
    workspace_modules: WorkspaceModules,
    store: Arc<dyn AccountStore>,
    one_time: Arc<dyn OneTimeStore>,
    sessions: Arc<dyn SessionStore>,
    identity: Arc<dyn IdentityProvider>,
    secrets: Arc<dyn LoginSecrets>,
    sink: Arc<dyn NotificationSink>,
    alerts: Arc<dyn ActiveAlertCount>,
    erasers: Vec<Arc<dyn UserDataEraser>>,
    clock: Arc<dyn Clock>,
    config: AccountsConfig,
    limiter: RateLimiter,
    /// One bucket for every anonymous sign-in start: each writes a state entry to Redis.
    web_login_limiter: RateLimiter,
    /// The per-address limit on sign-in starts; absent until [`Self::with_sign_in_limit`].
    sign_in_limit: Option<SignInLimit>,
}

/// A fixed one-minute budget per client address, counted in a shared store.
struct SignInLimit {
    counter: Arc<dyn WindowCounter>,
    per_minute: u32,
}

/// Width of a rate-limit window.
const WINDOW: Duration = Duration::from_secs(60);

fn login_key(state: &str) -> String {
    format!("login:{state}")
}

fn web_login_key(state: &str) -> String {
    format!("weblogin:{state}")
}

/// Lowercase hex SHA-256 of a secret value. The store and the one-time state keep this, never
/// the value.
pub(crate) fn session_digest(value: &str) -> String {
    use std::fmt::Write;
    Sha256::digest(value.as_bytes())
        .iter()
        .fold(String::with_capacity(64), |mut out, byte| {
            let _ = write!(out, "{byte:02x}");
            out
        })
}

/// A return target is accepted only as a local path inside `/app`; anything else, including
/// anything that could leave the origin or split a header, becomes the default.
fn safe_return_target(raw: Option<&str>) -> String {
    let acceptable = |path: &str| {
        path.len() <= 200
            && (path == "/app" || path.starts_with("/app/"))
            && path.chars().all(|c| c.is_ascii_graphic())
            && !path.contains(['\\', '%', '@', '?', '#'])
            && !path.contains("//")
            && !path
                .split('/')
                .any(|segment| segment == ".." || segment == ".")
    };
    match raw {
        Some(path) if acceptable(path) => path.to_owned(),
        _ => DEFAULT_RETURN.to_owned(),
    }
}

fn store_err(error: AccountsStoreError) -> AccountsError {
    match error {
        AccountsStoreError::Conflict => AccountsError::CharacterOwnedByAnotherUser,
        AccountsStoreError::WorkspaceMergeRefused => AccountsError::WorkspaceMergeRefused,
        AccountsStoreError::OwnerUnconfirmed => AccountsError::NeedsDiscordConfirmation,
        AccountsStoreError::OwnerMissing => {
            AccountsError::Identity(kernel::ErrorCategory::Authentication)
        }
        AccountsStoreError::Storage(message) => AccountsError::Store(message),
        AccountsStoreError::Contended(reason) => AccountsError::Store(reason.to_string()),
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
        sessions: Arc<dyn SessionStore>,
        identity: Arc<dyn IdentityProvider>,
        secrets: Arc<dyn LoginSecrets>,
        sink: Arc<dyn NotificationSink>,
        alerts: Arc<dyn ActiveAlertCount>,
        erasers: Vec<Arc<dyn UserDataEraser>>,
        clock: Arc<dyn Clock>,
        config: AccountsConfig,
    ) -> Self {
        Self {
            grants: None,
            stock: None,
            obligations: None,
            trips: None,
            finance: None,
            today: None,
            industry: None,
            colonies: None,
            planning: None,
            workspace_modules: WorkspaceModules::default(),
            limiter: RateLimiter::new(config.rate_limit_per_minute),
            web_login_limiter: RateLimiter::new(WEB_LOGIN_STARTS_PER_MINUTE),
            sign_in_limit: None,
            store,
            one_time,
            sessions,
            identity,
            secrets,
            sink,
            alerts,
            erasers,
            clock,
            config,
        }
    }

    /// Turns grants on: the console behind `/api/v1/grants`, the half of the OAuth callback that
    /// owns grant consent states, and the modules to tell when a character leaves a workspace or
    /// a workspace is erased. Without this call grants do not exist.
    #[must_use]
    pub fn with_grants(
        mut self,
        console: Arc<dyn GrantConsole>,
        callback: Arc<dyn GrantCallback>,
        listeners: Vec<Arc<dyn CharacterRemovalListener>>,
        erasers: Vec<Arc<dyn WorkspaceDataEraser>>,
    ) -> Self {
        self.grants = Some(GrantHooks {
            console,
            callback,
            listeners,
            erasers,
        });
        self
    }

    /// Turns the stock routes on (`/api/v1/stock`). Without this call they answer 404.
    #[must_use]
    pub fn with_stock(mut self, console: Arc<dyn StockConsole>) -> Self {
        self.stock = Some(console);
        self
    }

    /// Turns the obligations routes on (`/api/v1/obligations`). Without this call they answer 404.
    #[must_use]
    pub fn with_obligations(mut self, console: Arc<dyn kernel::ObligationsConsole>) -> Self {
        self.obligations = Some(console);
        self
    }

    /// Turns the finance routes on (`/api/v1/finance`). Without this call they answer 404.
    #[must_use]
    pub fn with_finance(mut self, console: Arc<dyn kernel::FinanceConsole>) -> Self {
        self.finance = Some(console);
        self
    }

    /// Turns the Today routes on (`/api/v1/today`). Without this call they answer 404.
    #[must_use]
    pub fn with_today(mut self, console: Arc<dyn kernel::TodayConsole>) -> Self {
        self.today = Some(console);
        self
    }

    /// The Today console, when it is on.
    #[must_use]
    pub fn today(&self) -> Option<&Arc<dyn kernel::TodayConsole>> {
        self.today.as_ref()
    }

    /// Turns the industry page routes on (`/api/v1/industry`). Without this call they answer 404.
    #[must_use]
    pub fn with_industry(mut self, console: Arc<dyn kernel::IndustryConsole>) -> Self {
        self.industry = Some(console);
        self
    }

    /// The industry console, when the industry module is on.
    #[must_use]
    pub fn industry(&self) -> Option<&Arc<dyn kernel::IndustryConsole>> {
        self.industry.as_ref()
    }

    /// Turns the colonies page routes on (`/api/v1/colonies`). Without this call they answer 404.
    #[must_use]
    pub fn with_colonies(mut self, console: Arc<dyn kernel::ColoniesConsole>) -> Self {
        self.colonies = Some(console);
        self
    }

    /// The colonies console, when the colonies module is on.
    #[must_use]
    pub fn colonies(&self) -> Option<&Arc<dyn kernel::ColoniesConsole>> {
        self.colonies.as_ref()
    }

    /// Turns the planning page routes on (`/api/v1/planning`). Without this call they answer 404.
    #[must_use]
    pub fn with_planning(mut self, console: Arc<dyn kernel::PlanningConsole>) -> Self {
        self.planning = Some(console);
        self
    }

    /// The planning console, when the planning module is on.
    #[must_use]
    pub fn planning(&self) -> Option<&Arc<dyn kernel::PlanningConsole>> {
        self.planning.as_ref()
    }

    /// The finance console, when the finance module is on.
    #[must_use]
    pub fn finance(&self) -> Option<&Arc<dyn kernel::FinanceConsole>> {
        self.finance.as_ref()
    }

    /// The obligations console, when the contracts module is on.
    #[must_use]
    pub fn obligations(&self) -> Option<&Arc<dyn kernel::ObligationsConsole>> {
        self.obligations.as_ref()
    }

    /// Turns the trip routes on (`/api/v1/trips`). Without this call they answer 404.
    #[must_use]
    pub fn with_trips(mut self, console: Arc<dyn TripConsole>) -> Self {
        self.trips = Some(console);
        self
    }

    /// The trip console, when logistics is on.
    #[must_use]
    pub fn trips(&self) -> Option<&Arc<dyn TripConsole>> {
        self.trips.as_ref()
    }

    /// The stock console, when inventory is on.
    #[must_use]
    pub fn stock(&self) -> Option<&Arc<dyn StockConsole>> {
        self.stock.as_ref()
    }

    /// Registers modules with per-workspace data that must follow a character's removal and the
    /// workspace's deletion even when grants are off. Their hooks are idempotent.
    #[must_use]
    pub fn with_workspace_modules(
        mut self,
        listeners: Vec<Arc<dyn CharacterRemovalListener>>,
        erasers: Vec<Arc<dyn WorkspaceDataEraser>>,
    ) -> Self {
        self.workspace_modules = WorkspaceModules { listeners, erasers };
        self
    }

    /// Adds to the modules registered by [`Self::with_workspace_modules`], so each module can
    /// register its own hooks without knowing the others.
    #[must_use]
    pub fn also_workspace_modules(
        mut self,
        listeners: Vec<Arc<dyn CharacterRemovalListener>>,
        erasers: Vec<Arc<dyn WorkspaceDataEraser>>,
    ) -> Self {
        self.workspace_modules.listeners.extend(listeners);
        self.workspace_modules.erasers.extend(erasers);
        self
    }

    /// Limits browser sign-in starts per client address, on top of the global limit. `counter`
    /// holds the counts (Redis in production, so every instance shares them and a restart only
    /// resets them). Without this call only the global limit applies.
    #[must_use]
    pub fn with_sign_in_limit(mut self, counter: Arc<dyn WindowCounter>, per_minute: u32) -> Self {
        self.sign_in_limit = Some(SignInLimit {
            counter,
            per_minute,
        });
        self
    }

    /// The grants console, when grants are on.
    #[must_use]
    pub fn grants(&self) -> Option<&Arc<dyn GrantConsole>> {
        self.grants.as_ref().map(|g| &g.console)
    }

    /// The grant half of the shared callback, when grants are on.
    #[must_use]
    pub fn grant_callback(&self) -> Option<&Arc<dyn GrantCallback>> {
        self.grants.as_ref().map(|g| &g.callback)
    }

    /// Tells every removal listener that `characters` left `workspace`. Idempotent on the
    /// listener side; a failure is returned so the caller can fail and be retried.
    async fn characters_removed(
        &self,
        workspace: &WorkspaceId,
        characters: &[EveCharacterId],
    ) -> Result<(), AccountsError> {
        let grant_listeners = self.grants.iter().flat_map(|g| g.listeners.iter());
        for listener in grant_listeners.chain(&self.workspace_modules.listeners) {
            for character in characters {
                listener
                    .character_removed(workspace, *character)
                    .await
                    .map_err(|error| {
                        tracing::warn!(category = ?error.category, "character removal hook failed");
                        AccountsError::Store("character removal hook failed".into())
                    })?;
            }
        }
        Ok(())
    }

    /// Tells the removal listeners about every character that left a workspace and was not yet
    /// handled: a logout, or a sold character moving to another workspace through Discord or
    /// web sign-in. The rows are written in the transaction that removes the character, so a
    /// failure or a restart here only delays the cleanup. Each row is cleared after every
    /// listener ran; a failure leaves it for the next call and is returned after the rest ran.
    pub async fn run_pending_removals(&self) -> Result<(), AccountsError> {
        // The grants listeners hold credentials. Without them (grants off) the rows are kept,
        // so a later start with grants on still cleans up what was removed meanwhile; the
        // workspace modules are told again each time, which their idempotent hooks allow.
        let grants_listening = self
            .grants
            .as_ref()
            .is_some_and(|g| !g.listeners.is_empty());
        if !grants_listening && self.workspace_modules.listeners.is_empty() {
            return Ok(());
        }
        let pending = self.store.pending_removals().await.map_err(store_err)?;
        let mut failed = false;
        for (workspace, character) in pending {
            match self.characters_removed(&workspace, &[character]).await {
                Ok(()) if grants_listening => self
                    .store
                    .clear_removal(&workspace, character)
                    .await
                    .map_err(store_err)?,
                Ok(()) => {}
                Err(_) => failed = true,
            }
        }
        if failed {
            return Err(AccountsError::Store("character removal hook failed".into()));
        }
        Ok(())
    }

    /// Like [`Self::run_pending_removals`] for callers that already succeeded at their own job:
    /// a failure is logged and the rows stay for the next attempt.
    async fn retry_pending_removals(&self) {
        if let Err(error) = self.run_pending_removals().await {
            tracing::warn!(%error, "character removal cleanup is still pending");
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
            .link_character(user, &claim, self.clock.now())
            .await
            .map_err(store_err)?;
        // A sold character moved here: its old workspace must lose the grant (see below).
        self.retry_pending_removals().await;
        Ok(LinkOutcome {
            user,
            character_id: claim.character_id,
            name: claim.name,
            newly_linked: result == LinkResult::Linked,
        })
    }

    /// Starts a browser sign-in with EVE SSO (ADR 0028). Nothing about the user is known yet:
    /// the state is bound to the initiating browser, not to an account.
    pub async fn begin_web_login(
        &self,
        return_to: Option<&str>,
    ) -> Result<WebLoginStart, AccountsError> {
        self.begin_web_login_from(None, return_to).await
    }

    /// [`Self::begin_web_login`] for a request from `client`, when its address is known. The
    /// address is used only to count; a refused address does not use up the global budget.
    pub async fn begin_web_login_from(
        &self,
        client: Option<IpAddr>,
        return_to: Option<&str>,
    ) -> Result<WebLoginStart, AccountsError> {
        if let (Some(limit), Some(client)) = (&self.sign_in_limit, client) {
            let window = self.clock.now().as_i64().div_euclid(60_000);
            let key = format!("web-sign-in:{}:{window}", rate_limit_key(client));
            // The counter outlives its window by one more, so a late increment cannot revive it.
            let count = limit
                .counter
                .increment(&key, WINDOW * 2)
                .await
                .map_err(|error| {
                    tracing::warn!(category = ?error.category, "sign-in rate counter unavailable");
                    AccountsError::Store("rate limit unavailable".into())
                })?;
            if count > u64::from(limit.per_minute) {
                return Err(AccountsError::RateLimited);
            }
        }
        if !self
            .web_login_limiter
            .allow(DiscordUserId::new(0), self.clock.now())
        {
            return Err(AccountsError::RateLimited);
        }
        let state = self.secrets.state()?;
        let (verifier, challenge) = self.secrets.pkce()?;
        let binding = SecretString::from(self.secrets.state()?);
        let url = self.identity.authorize_url(&state, &challenge).await?;
        let pending = serde_json::to_string(&PendingWebLogin {
            verifier: verifier.expose_secret().to_owned(),
            binding_digest: session_digest(binding.expose_secret()),
            return_to: safe_return_target(return_to),
        })
        .map_err(|e| AccountsError::Store(e.to_string()))?;
        let stored = self
            .one_time
            .put(&web_login_key(&state), &pending, self.config.state_ttl)
            .await
            .map_err(port_err)?;
        if !stored {
            return Err(AccountsError::Store("login state collision".into()));
        }
        Ok(WebLoginStart { url, binding })
    }

    /// Finishes a browser sign-in. The state is consumed first, then the browser binding is
    /// checked, so a replayed, foreign or expired attempt never reaches EVE.
    pub async fn complete_web_login(
        &self,
        state: &str,
        code: &str,
        binding: &str,
    ) -> Result<WebSession, AccountsError> {
        if state.is_empty() || state.len() > MAX_STATE_LEN {
            return Err(AccountsError::InvalidOrExpiredLogin);
        }
        let raw = self
            .one_time
            .take(&web_login_key(state))
            .await
            .map_err(port_err)?
            .ok_or(AccountsError::InvalidOrExpiredLogin)?;
        self.finish_web_login(&raw, code, binding).await
    }

    /// Finishes whichever login the callback belongs to: a browser sign-in when the state was
    /// started by [`AccountsService::begin_web_login`], otherwise a Discord login. `binding` is
    /// the browser's login cookie, if it sent one; only a browser sign-in needs it.
    pub async fn complete_callback(
        &self,
        state: &str,
        code: &str,
        binding: Option<&str>,
    ) -> Result<CallbackOutcome, AccountsError> {
        if state.is_empty() || state.len() > MAX_STATE_LEN {
            return Err(AccountsError::InvalidOrExpiredLogin);
        }
        match self
            .one_time
            .take(&web_login_key(state))
            .await
            .map_err(port_err)?
        {
            Some(raw) => self
                .finish_web_login(&raw, code, binding.unwrap_or(""))
                .await
                .map(CallbackOutcome::SignedIn),
            None => self
                .complete_login(state, code)
                .await
                .map(CallbackOutcome::Linked),
        }
    }

    async fn finish_web_login(
        &self,
        raw: &str,
        code: &str,
        binding: &str,
    ) -> Result<WebSession, AccountsError> {
        let pending: PendingWebLogin = serde_json::from_str(raw).map_err(|_| {
            tracing::warn!("stored web login state could not be read");
            AccountsError::InvalidOrExpiredLogin
        })?;
        if binding.is_empty()
            || binding.len() > MAX_TOKEN_LEN
            || session_digest(binding) != pending.binding_digest
        {
            return Err(AccountsError::InvalidOrExpiredLogin);
        }
        let verifier = SecretString::from(pending.verifier);
        let claim = self.identity.exchange(code, &verifier).await?;
        let signed_in = self
            .store
            .web_sign_in(&claim, self.clock.now())
            .await
            .map_err(store_err)?;
        // A character that changed accounts left its old workspace in the sign-in transaction,
        // which also recorded the removal; this runs it, and any that an earlier attempt missed.
        self.retry_pending_removals().await;
        let (token, expires_at) = self.open_session(&signed_in.workspace).await?;
        Ok(WebSession {
            token,
            workspace: signed_in.workspace,
            expires_at,
            return_to: pending.return_to,
            outcome: signed_in.outcome,
        })
    }

    async fn open_session(
        &self,
        workspace: &WorkspaceId,
    ) -> Result<(SecretString, UnixMillis), AccountsError> {
        let token = self.secrets.state()?;
        let ttl = self.config.session_ttl;
        let ttl_ms = i64::try_from(ttl.as_millis()).unwrap_or(i64::MAX);
        let expires_at = UnixMillis(self.clock.now().as_i64().saturating_add(ttl_ms));
        let record = SessionRecord {
            workspace: workspace.clone(),
            expires_at,
        };
        let created = self
            .sessions
            .create(&session_digest(&token), &record, ttl)
            .await
            .map_err(port_err)?;
        if !created {
            return Err(AccountsError::Store("session collision".into()));
        }
        Ok((SecretString::from(token), expires_at))
    }

    /// The workspace a browser session acts for. Anything but a live session of an existing
    /// workspace is `Unauthenticated`; a failing session store is an error, never access.
    pub async fn session_actor(&self, token: &str) -> Result<WorkspaceId, AccountsError> {
        if token.is_empty() || token.len() > MAX_TOKEN_LEN {
            return Err(AccountsError::Unauthenticated);
        }
        let digest = session_digest(token);
        let record = self
            .sessions
            .get(&digest)
            .await
            .map_err(port_err)?
            .ok_or(AccountsError::Unauthenticated)?;
        let live = record.expires_at > self.clock.now()
            && self
                .store
                .workspace(&record.workspace)
                .await
                .map_err(store_err)?
                .is_some();
        if !live {
            if let Err(error) = self.sessions.revoke(&digest).await {
                tracing::warn!(category = ?error.category, "could not drop a dead session");
            }
            return Err(AccountsError::Unauthenticated);
        }
        Ok(record.workspace)
    }

    /// How long a browser session lasts, for the cookie's `Max-Age`.
    #[must_use]
    pub fn session_ttl(&self) -> Duration {
        self.config.session_ttl
    }

    /// The anti-forgery token of a session: derived from the cookie value, so it needs no
    /// storage and no other site can read it. Handed to the page by `/api/v1/me`, sent back in
    /// a header on every state-changing request.
    #[must_use]
    pub fn csrf_token(&self, session_token: &str) -> String {
        session_digest(&format!("csrf:{session_token}"))
    }

    /// Whether `presented` is the anti-forgery token of `session_token`. Compares in constant
    /// time, and never matches an empty session.
    #[must_use]
    pub fn csrf_matches(&self, session_token: &str, presented: &str) -> bool {
        if session_token.is_empty() || presented.len() != 64 {
            return false;
        }
        let expected = self.csrf_token(session_token);
        expected
            .bytes()
            .zip(presented.bytes())
            .fold(0_u8, |diff, (a, b)| diff | (a ^ b))
            == 0
    }

    /// Signs the browser out. Idempotent. Does not touch linked characters (unlike
    /// [`AccountsService::logout`]).
    pub async fn end_session(&self, token: &str) -> Result<(), AccountsError> {
        if token.is_empty() || token.len() > MAX_TOKEN_LEN {
            return Ok(());
        }
        self.sessions
            .revoke(&session_digest(token))
            .await
            .map_err(port_err)
    }

    /// Burns a login state without using it (the user cancelled or the callback was incomplete).
    pub async fn cancel_login(&self, state: &str) {
        if state.is_empty() || state.len() > MAX_STATE_LEN {
            return;
        }
        for key in [login_key(state), web_login_key(state)] {
            if let Err(error) = self.one_time.take(&key).await {
                tracing::warn!(category = ?error.category, "could not discard login state");
            }
        }
    }

    /// Deletes everything stored about `user` (ADR 0025): every module's data through its
    /// eraser, then the account itself, then the erasers again to catch rows created meanwhile.
    /// Returns the rows removed. Every step is idempotent, so after an error the user can repeat
    /// the command; the account row goes last, so a failed first pass leaves it in place.
    pub async fn delete_account(&self, user: DiscordUserId) -> Result<u64, AccountsError> {
        // Sign the browsers out first: on failure the account still exists and the user can
        // repeat the command. `session_actor` also refuses sessions of a deleted workspace.
        if let Some(workspace) = self
            .store
            .discord_workspace(user)
            .await
            .map_err(store_err)?
        {
            self.sessions
                .revoke_workspace(&workspace)
                .await
                .map_err(port_err)?;
        }
        let workspace = self
            .store
            .discord_workspace(user)
            .await
            .map_err(store_err)?;
        let mut removed = self.erase_everywhere(user, workspace.as_ref()).await?;
        removed += self.store.delete_user(user).await.map_err(store_err)?;
        removed += self.erase_everywhere(user, workspace.as_ref()).await?;
        tracing::info!(rows = removed, "account deleted");
        Ok(removed)
    }

    async fn erase_everywhere(
        &self,
        user: DiscordUserId,
        workspace: Option<&WorkspaceId>,
    ) -> Result<u64, AccountsError> {
        let mut removed = 0;
        if let Some(workspace) = workspace {
            let grant_erasers = self.grants.iter().flat_map(|g| g.erasers.iter());
            for eraser in grant_erasers.chain(&self.workspace_modules.erasers) {
                removed += eraser.erase_workspace(workspace).await.map_err(|error| {
                    tracing::warn!(
                        module = eraser.module(),
                        category = ?error.category,
                        "workspace data erase failed"
                    );
                    AccountsError::Store("workspace data erase failed".into())
                })?;
            }
        }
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

    /// The dashboard data of the actor's own workspace; any other workspace is `NotFound`, exactly
    /// like a missing one.
    pub async fn dashboard(
        &self,
        actor: &WorkspaceId,
        requested: &WorkspaceId,
    ) -> Result<DashboardView, AccountsError> {
        let view = self.workspace_view(actor, requested).await?;
        let Some(user) = view.discord_user else {
            return Ok(DashboardView { discord: None });
        };
        let record = self.store.user(user).await.map_err(store_err)?;
        let active_alerts = match self.alerts.active_alerts(requested).await {
            Ok(count) => Some(count),
            Err(error) => {
                tracing::warn!(category = ?error.category, "alert count unavailable for dashboard");
                None
            }
        };
        Ok(DashboardView {
            discord: Some(DiscordStatus {
                consent_at: record.as_ref().and_then(|r| r.consent_at),
                delivery: record
                    .as_ref()
                    .map_or(DeliveryState::Unknown, |r| r.delivery),
                active_alerts,
            }),
        })
    }

    /// Unlinks every character. Consent and delivery state stay; no credentials exist to revoke.
    pub async fn logout(&self, user: DiscordUserId) -> Result<u32, AccountsError> {
        // The unlink records the removal of each character in its own transaction, then the
        // listeners run. Unlinking first matters: a consent that finishes while this runs checks
        // membership again after storing its grant, so it either sees the character gone and
        // undoes itself, or stores before the listener runs and is removed by it. If a listener
        // fails the characters stay unlinked and the removal stays pending; running logout again
        // (or any later sign-in) retries it.
        let removed = self.store.unlink_all(user).await.map_err(store_err)?;
        self.run_pending_removals().await?;
        Ok(removed)
    }

    /// The Discord user's primary linked character, if any. Cheaper than [`Self::profile`].
    pub async fn linked_character(
        &self,
        user: DiscordUserId,
    ) -> Result<Option<LinkedCharacter>, AccountsError> {
        let characters = self.store.characters(user).await.map_err(store_err)?;
        Ok(characters
            .iter()
            .find(|c| c.is_primary)
            .or(characters.first())
            .cloned())
    }

    pub async fn profile(&self, user: DiscordUserId) -> Result<Profile, AccountsError> {
        let characters = self.store.characters(user).await.map_err(store_err)?;
        let record = self.store.user(user).await.map_err(store_err)?;
        // Alerts can exist before the user has signed in anywhere, so the workspace they are
        // counted under is made now if it does not exist yet.
        let workspace = self.discord_actor(user).await?;
        let active_alerts = match self.alerts.active_alerts(&workspace).await {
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn command_admission_shares_the_accounts_limit() {
        let h = harness_with_limit(2).await;
        let gate: &dyn CommandAdmission = h.svc.as_ref();
        assert!(gate.admit(u(1)));
        assert!(h.svc.admit_command(u(1)).is_ok());
        assert!(!gate.admit(u(1)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn login_ttl_reports_the_configured_lifetime() {
        let h = harness().await;
        assert_eq!(h.svc.login_ttl(), Duration::from_secs(600));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_state_never_calls_identity() {
        let h = harness().await;
        assert_eq!(
            h.svc.complete_login("nope", "code").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn state_for_user_a_never_links_to_user_b() {
        let h = harness().await;
        let state_a = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        let _state_b = state_of(&h.svc.begin_login(u(2)).await.unwrap());
        h.svc.complete_login(&state_a, "code").await.unwrap();
        assert_eq!(h.store.characters(u(1)).await.unwrap().len(), 1);
        assert!(h.store.characters(u(2)).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
            owner_hash: None,
        }));
        assert_eq!(
            h.svc.complete_login(&s, "c").await.unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn another_actors_workspace_is_indistinguishable_from_a_missing_one() {
        let h = harness().await;
        h.store
            .link_character(
                u(1),
                &crate::IdentityClaim {
                    character_id: EveCharacterId::new(9001),
                    name: "Same Name".into(),
                    owner_hash: None,
                },
                UnixMillis(1),
            )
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn dashboard_of_a_web_only_workspace_has_no_discord_part() {
        let h = harness().await;
        let id = h
            .store
            .web_sign_in(
                &crate::IdentityClaim {
                    character_id: EveCharacterId::new(9001),
                    name: "Web Pilot".into(),
                    owner_hash: Some("A".into()),
                },
                UnixMillis(1),
            )
            .await
            .unwrap()
            .workspace;
        let view = h.svc.dashboard(&id, &id).await.unwrap();
        assert_eq!(view.discord, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn dashboard_reports_consent_delivery_and_the_alert_count_of_the_attached_discord_user() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        let ws = h.svc.discord_actor(u(1)).await.unwrap();
        let before = h.svc.dashboard(&ws, &ws).await.unwrap().discord.unwrap();
        assert_eq!(before.consent_at, None);
        assert_eq!(before.delivery, DeliveryState::Unknown);

        h.store.record_consent(u(1), UnixMillis(5)).await.unwrap();
        h.store
            .record_delivery(
                u(1),
                DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked),
                UnixMillis(6),
            )
            .await
            .unwrap();
        *h.alerts.0.lock().unwrap() = Ok(3);
        let after = h.svc.dashboard(&ws, &ws).await.unwrap().discord.unwrap();
        assert_eq!(after.consent_at, Some(UnixMillis(5)));
        assert_eq!(
            after.delivery,
            DeliveryState::NeedsAttention(DeliveryFailureCode::Blocked)
        );
        assert_eq!(after.active_alerts, Some(3));
    }

    fn addr(text: &str) -> Option<std::net::IpAddr> {
        Some(text.parse().unwrap())
    }

    async fn limited(per_minute: u32) -> (Harness, Arc<FakeCounter>) {
        let counter = Arc::new(FakeCounter::default());
        let c = counter.clone();
        let h = harness_configured(100, move |svc| svc.with_sign_in_limit(c, per_minute)).await;
        (h, counter)
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_address_cannot_start_more_sign_ins_than_its_limit_but_others_can() {
        let (h, _) = limited(2).await;
        for _ in 0..2 {
            h.svc
                .begin_web_login_from(addr("203.0.113.9"), None)
                .await
                .unwrap();
        }
        assert_eq!(
            h.svc
                .begin_web_login_from(addr("203.0.113.9"), None)
                .await
                .unwrap_err(),
            AccountsError::RateLimited
        );
        h.svc
            .begin_web_login_from(addr("203.0.113.10"), None)
            .await
            .unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_address_limit_resets_with_the_minute_of_the_injected_clock() {
        let (h, _) = limited(1).await;
        h.svc
            .begin_web_login_from(addr("203.0.113.9"), None)
            .await
            .unwrap();
        assert!(h
            .svc
            .begin_web_login_from(addr("203.0.113.9"), None)
            .await
            .is_err());
        h.clock.advance(Duration::from_secs(60));
        h.svc
            .begin_web_login_from(addr("203.0.113.9"), None)
            .await
            .unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_ipv6_network_shares_one_budget() {
        let (h, _) = limited(1).await;
        h.svc
            .begin_web_login_from(addr("2001:db8:1:2::1"), None)
            .await
            .unwrap();
        assert_eq!(
            h.svc
                .begin_web_login_from(addr("2001:db8:1:2:ffff::9"), None)
                .await
                .unwrap_err(),
            AccountsError::RateLimited
        );
        h.svc
            .begin_web_login_from(addr("2001:db8:1:3::1"), None)
            .await
            .unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_refused_address_does_not_use_up_the_global_budget() {
        let (h, _) = limited(1).await;
        h.svc
            .begin_web_login_from(addr("203.0.113.1"), None)
            .await
            .unwrap();
        for _ in 0..200 {
            assert!(h
                .svc
                .begin_web_login_from(addr("203.0.113.1"), None)
                .await
                .is_err());
        }
        // 59 more sign-ins fit in the global budget of 60 a minute.
        for n in 2..=60u8 {
            h.svc
                .begin_web_login_from(addr(&format!("198.51.100.{n}")), None)
                .await
                .unwrap();
        }
        assert_eq!(
            h.svc
                .begin_web_login_from(addr("198.51.100.200"), None)
                .await
                .unwrap_err(),
            AccountsError::RateLimited
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_global_limit_still_applies_without_an_address_or_a_counter() {
        let h = harness().await;
        for _ in 0..60 {
            h.svc.begin_web_login_from(None, None).await.unwrap();
        }
        assert_eq!(
            h.svc.begin_web_login_from(None, None).await.unwrap_err(),
            AccountsError::RateLimited
        );
        let (h, counter) = limited(1).await;
        for _ in 0..3 {
            h.svc.begin_web_login_from(None, None).await.unwrap();
        }
        assert!(counter.counts.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failing_counter_refuses_the_sign_in_instead_of_skipping_the_limit() {
        let (h, counter) = limited(5).await;
        *counter.fail.lock().unwrap() = true;
        assert!(matches!(
            h.svc
                .begin_web_login_from(addr("203.0.113.9"), None)
                .await
                .unwrap_err(),
            AccountsError::Store(_)
        ));
        assert!(h.one_time.entries.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn address_counters_expire_after_their_minute_and_never_hold_the_raw_address_key_forever()
    {
        let (h, counter) = limited(5).await;
        h.svc
            .begin_web_login_from(addr("203.0.113.9"), None)
            .await
            .unwrap();
        assert_eq!(
            *counter.ttls.lock().unwrap(),
            vec![Duration::from_secs(120)]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn linked_character_is_the_primary_one_and_absent_without_a_link() {
        let h = harness().await;
        assert_eq!(h.svc.linked_character(u(1)).await.unwrap(), None);
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        assert_eq!(
            h.svc.linked_character(u(1)).await.unwrap().unwrap().name,
            "Test Pilot"
        );
        assert_eq!(h.svc.linked_character(u(2)).await.unwrap(), None);
        h.svc.logout(u(1)).await.unwrap();
        assert_eq!(h.svc.linked_character(u(1)).await.unwrap(), None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn alert_counts_are_asked_for_by_workspace() {
        let h = harness().await;
        let ws = h.svc.discord_actor(u(1)).await.unwrap();
        h.svc.dashboard(&ws, &ws).await.unwrap();
        h.svc.profile(u(1)).await.unwrap();
        assert_eq!(*h.alerts.1.lock().unwrap(), vec![ws.clone(), ws]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn profile_of_a_user_without_a_workspace_still_shows_their_alerts() {
        // Alerts can be created before the user ever signs in, so no workspace exists yet.
        let h = harness().await;
        *h.alerts.0.lock().unwrap() = Ok(3);
        let profile = h.svc.profile(u(9)).await.unwrap();
        assert_eq!(profile.active_alerts, 3);
        let ws = h.svc.discord_actor(u(9)).await.unwrap();
        assert_eq!(*h.alerts.1.lock().unwrap(), vec![ws]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn dashboard_says_the_alert_count_is_unavailable_instead_of_showing_zero() {
        let h = harness().await;
        let ws = h.svc.discord_actor(u(1)).await.unwrap();
        *h.alerts.0.lock().unwrap() = Err(());
        let view = h.svc.dashboard(&ws, &ws).await.unwrap().discord.unwrap();
        assert_eq!(view.active_alerts, None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn dashboard_of_another_workspace_is_not_found_like_a_missing_one() {
        let h = harness().await;
        let first = h.svc.discord_actor(u(1)).await.unwrap();
        let second = h.svc.discord_actor(u(2)).await.unwrap();
        let missing: kernel::WorkspaceId = "0123456789abcdef0123456789abcdef".parse().unwrap();
        let foreign = h.svc.dashboard(&second, &first).await.unwrap_err();
        let absent = h.svc.dashboard(&second, &missing).await.unwrap_err();
        assert_eq!(foreign, AccountsError::NotFound);
        assert_eq!(foreign, absent);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_actor_is_created_once_and_reused() {
        let h = harness().await;
        let a = h.svc.discord_actor(u(5)).await.unwrap();
        h.clock.advance(Duration::from_secs(60));
        assert_eq!(h.svc.discord_actor(u(5)).await.unwrap(), a);
        let view = h.svc.workspace_view(&a, &a).await.unwrap();
        assert_eq!(view.created_at, UnixMillis(START_MS));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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

    fn owned_claim(id: u64, name: &str, owner: &str) -> crate::IdentityClaim {
        crate::IdentityClaim {
            character_id: EveCharacterId::new(id),
            name: name.into(),
            owner_hash: Some(owner.into()),
        }
    }

    /// Starts and finishes a web sign-in the way the HTTP layer will.
    async fn web_sign_in(
        h: &Harness,
        return_to: Option<&str>,
    ) -> Result<WebSession, AccountsError> {
        let start = h.svc.begin_web_login(return_to).await?;
        let state = state_of(&start.url);
        h.svc
            .complete_web_login(&state, "code", start.binding.expose_secret())
            .await
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn begin_web_login_keeps_state_bound_to_the_browser_without_the_binding_itself() {
        let h = harness().await;
        let start = h.svc.begin_web_login(None).await.unwrap();
        let state = state_of(&start.url);
        let entries = h.one_time.entries.lock().unwrap();
        let (value, ttl) = entries.get(&format!("weblogin:{state}")).unwrap();
        assert_eq!(*ttl, Duration::from_secs(600));
        assert!(!value.contains(start.binding.expose_secret()));
        assert!(!entries.contains_key(&format!("login:{state}")));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn web_sign_in_of_a_new_character_opens_a_session_for_a_new_workspace() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        assert_eq!(session.outcome, crate::WebSignInOutcome::NewWorkspace);
        assert_eq!(session.return_to, "/app/");
        assert_eq!(session.expires_at, UnixMillis(START_MS + 12 * 3600 * 1000));
        let actor = h
            .svc
            .session_actor(session.token.expose_secret())
            .await
            .unwrap();
        assert_eq!(actor, session.workspace);
        let view = h.svc.workspace_view(&actor, &actor).await.unwrap();
        assert_eq!(view.characters.len(), 1);
        assert_eq!(view.discord_user, None);
        // Only a digest is stored, never the token.
        let entries = h.sessions.entries.lock().unwrap();
        assert!(!entries.contains_key(session.token.expose_secret()));
        assert_eq!(entries.len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_binding_from_another_browser_burns_the_state_before_reaching_eve() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let start = h.svc.begin_web_login(None).await.unwrap();
        let state = state_of(&start.url);
        assert_eq!(
            h.svc
                .complete_web_login(&state, "code", "some-other-browsers-binding")
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
        assert_eq!(
            h.svc
                .complete_web_login(&state, "code", start.binding.expose_secret())
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.sessions.count(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_web_sign_in_callback_cannot_be_replayed() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let start = h.svc.begin_web_login(None).await.unwrap();
        let state = state_of(&start.url);
        h.svc
            .complete_web_login(&state, "code", start.binding.expose_secret())
            .await
            .unwrap();
        assert_eq!(
            h.svc
                .complete_web_login(&state, "code", start.binding.expose_secret())
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.sessions.count(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_unknown_or_oversized_web_state_never_reaches_eve() {
        let h = harness().await;
        for state in ["", "nope", &"x".repeat(500)] {
            assert_eq!(
                h.svc
                    .complete_web_login(state, "code", "binding")
                    .await
                    .unwrap_err(),
                AccountsError::InvalidOrExpiredLogin
            );
        }
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn only_local_app_paths_are_accepted_as_return_targets() {
        let h = harness().await;
        let cases = [
            (Some("/app/alerts"), "/app/alerts"),
            (Some("/app"), "/app"),
            (None, "/app/"),
            (Some("https://evil.test/"), "/app/"),
            (Some("//evil.test/app/"), "/app/"),
            (Some("/\\evil.test"), "/app/"),
            (Some("/app/../metrics"), "/app/"),
            (Some("/app/%2e%2e/metrics"), "/app/"),
            (Some("/application"), "/app/"),
            (Some("/api/v1/me"), "/app/"),
            (Some("/app/x\r\nSet-Cookie: a=b"), "/app/"),
        ];
        for (index, (raw, expected)) in cases.into_iter().enumerate() {
            h.identity
                .set(Ok(owned_claim(100 + index as u64, "Pilot", "A")));
            let session = web_sign_in(&h, raw).await.unwrap();
            assert_eq!(session.return_to, expected, "{raw:?}");
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_character_linked_before_owners_were_kept_must_confirm_in_discord_first() {
        let h = harness().await;
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        h.identity
            .set(Ok(owned_claim(2_112_625_428, "Test Pilot", "A")));
        assert_eq!(
            web_sign_in(&h, None).await.unwrap_err(),
            AccountsError::NeedsDiscordConfirmation
        );
        assert_eq!(h.sessions.count(), 0);
        // One Discord login with an owner claim confirms it; the web then works.
        let s = state_of(&h.svc.begin_login(u(1)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        assert!(web_sign_in(&h, None).await.is_ok());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_session_stops_at_its_absolute_lifetime_even_if_the_store_keeps_it() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        let token = session.token.expose_secret();
        h.clock.advance(Duration::from_secs(12 * 3600 - 1));
        h.svc.session_actor(token).await.unwrap();
        // Using it did not extend it.
        h.clock.advance(Duration::from_secs(2));
        assert_eq!(
            h.svc.session_actor(token).await.unwrap_err(),
            AccountsError::Unauthenticated
        );
        h.sessions
            .ignore_ttl
            .store(true, std::sync::atomic::Ordering::SeqCst);
        assert_eq!(
            h.svc.session_actor(token).await.unwrap_err(),
            AccountsError::Unauthenticated
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failing_session_store_denies_and_is_not_mistaken_for_a_signed_out_user() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        h.sessions
            .down
            .store(true, std::sync::atomic::Ordering::SeqCst);
        let error = h
            .svc
            .session_actor(session.token.expose_secret())
            .await
            .unwrap_err();
        assert!(matches!(error, AccountsError::Store(_)), "{error:?}");
        assert!(web_sign_in(&h, None).await.is_err());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_empty_and_oversized_tokens_are_unauthenticated() {
        let h = harness().await;
        for token in ["", "not-a-session", &"x".repeat(500)] {
            assert_eq!(
                h.svc.session_actor(token).await.unwrap_err(),
                AccountsError::Unauthenticated
            );
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn ending_a_session_signs_out_the_browser_but_keeps_the_character() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        let token = session.token.expose_secret();
        h.svc.end_session(token).await.unwrap();
        h.svc.end_session(token).await.unwrap();
        assert_eq!(
            h.svc.session_actor(token).await.unwrap_err(),
            AccountsError::Unauthenticated
        );
        let view = h
            .svc
            .workspace_view(&session.workspace, &session.workspace)
            .await
            .unwrap();
        assert_eq!(view.characters.len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deleting_an_account_revokes_its_sessions() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        let s = state_of(&h.svc.begin_login(u(7)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        // Discord user 7 now shares the web workspace.
        assert_eq!(h.svc.discord_actor(u(7)).await.unwrap(), session.workspace);
        h.svc.delete_account(u(7)).await.unwrap();
        assert_eq!(
            h.svc
                .session_actor(session.token.expose_secret())
                .await
                .unwrap_err(),
            AccountsError::Unauthenticated
        );
        assert_eq!(h.sessions.count(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_session_whose_workspace_no_longer_exists_is_not_honored() {
        let h = harness().await;
        let gone: kernel::WorkspaceId = "0123456789abcdef0123456789abcdef".parse().unwrap();
        let token = "forged-or-left-behind";
        h.sessions.entries.lock().unwrap().insert(
            crate::service::session_digest(token),
            (
                kernel::SessionRecord {
                    workspace: gone,
                    expires_at: UnixMillis(START_MS + 1_000),
                },
                START_MS + 1_000,
            ),
        );
        assert_eq!(
            h.svc.session_actor(token).await.unwrap_err(),
            AccountsError::Unauthenticated
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_joins_the_web_workspace_of_the_same_character() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let session = web_sign_in(&h, None).await.unwrap();
        let s = state_of(&h.svc.begin_login(u(7)).await.unwrap());
        let outcome = h.svc.complete_login(&s, "c").await.unwrap();
        assert!(outcome.newly_linked);
        assert_eq!(h.svc.discord_actor(u(7)).await.unwrap(), session.workspace);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_login_with_its_own_data_is_refused_a_web_workspace_with_a_clear_message() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(8, "Discord Pilot", "X")));
        let s = state_of(&h.svc.begin_login(u(7)).await.unwrap());
        h.svc.complete_login(&s, "c").await.unwrap();
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        web_sign_in(&h, None).await.unwrap();
        let s = state_of(&h.svc.begin_login(u(7)).await.unwrap());
        let error = h.svc.complete_login(&s, "c").await.unwrap_err();
        assert_eq!(error, AccountsError::WorkspaceMergeRefused);
        assert!(error.user_message().contains("cannot be joined"));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_callback_path_serves_both_kinds_of_login() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let web = h.svc.begin_web_login(None).await.unwrap();
        let outcome = h
            .svc
            .complete_callback(&state_of(&web.url), "c", Some(web.binding.expose_secret()))
            .await
            .unwrap();
        assert!(matches!(outcome, CallbackOutcome::SignedIn(_)));
        // A Discord login still lands as a link, even when the browser carries a binding.
        let discord = state_of(&h.svc.begin_login(u(9)).await.unwrap());
        h.identity.set(Ok(owned_claim(6, "Six", "B")));
        let outcome = h
            .svc
            .complete_callback(&discord, "c", Some("a-stale-binding-cookie"))
            .await
            .unwrap();
        assert!(matches!(outcome, CallbackOutcome::Linked(link) if link.user == u(9)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_web_state_without_its_binding_is_burned_and_never_reaches_eve() {
        let h = harness().await;
        let web = h.svc.begin_web_login(None).await.unwrap();
        let state = state_of(&web.url);
        assert_eq!(
            h.svc
                .complete_callback(&state, "c", None)
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
        assert_eq!(h.identity.calls(), 0);
        assert_eq!(
            h.svc
                .complete_callback(&state, "c", Some(web.binding.expose_secret()))
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn cancelling_burns_a_web_state_as_well_as_a_discord_one() {
        let h = harness().await;
        let web = h.svc.begin_web_login(None).await.unwrap();
        let state = state_of(&web.url);
        h.svc.cancel_login(&state).await;
        assert!(h.one_time.entries.lock().unwrap().is_empty());
        assert_eq!(
            h.svc
                .complete_web_login(&state, "c", web.binding.expose_secret())
                .await
                .unwrap_err(),
            AccountsError::InvalidOrExpiredLogin
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_csrf_token_belongs_to_one_session_and_is_not_the_cookie() {
        let h = harness().await;
        h.identity.set(Ok(owned_claim(5, "Five", "A")));
        let first = web_sign_in(&h, None).await.unwrap();
        h.identity.set(Ok(owned_claim(6, "Six", "B")));
        let second = web_sign_in(&h, None).await.unwrap();
        let (a, b) = (first.token.expose_secret(), second.token.expose_secret());
        let csrf = h.svc.csrf_token(a);
        assert_eq!(csrf, h.svc.csrf_token(a));
        assert_ne!(csrf, h.svc.csrf_token(b));
        assert_ne!(csrf, a);
        assert!(h.svc.csrf_matches(a, &csrf));
        assert!(!h.svc.csrf_matches(b, &csrf));
        assert!(!h.svc.csrf_matches(a, ""));
        assert!(!h.svc.csrf_matches(a, a));
        assert!(!h.svc.csrf_matches("", &h.svc.csrf_token("")));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn anonymous_web_sign_in_starts_are_limited_so_they_cannot_flood_the_state_store() {
        let h = harness().await;
        for _ in 0..60 {
            h.svc.begin_web_login(None).await.unwrap();
        }
        assert_eq!(
            h.svc.begin_web_login(None).await.unwrap_err(),
            AccountsError::RateLimited
        );
        assert_eq!(h.one_time.entries.lock().unwrap().len(), 60);
        h.clock.advance(Duration::from_secs(61));
        h.svc.begin_web_login(None).await.unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn profile_survives_alert_count_failure() {
        let h = harness().await;
        *h.alerts.0.lock().unwrap() = Err(());
        assert_eq!(h.svc.profile(u(1)).await.unwrap().active_alerts, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn blocked_sets_needs_attention() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Blocked));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::NeedsAttention(DeliveryFailureCode::Blocked)
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn other_permanent_failure_sets_needs_attention_other() {
        let h = harness().await;
        h.sink.set(Err(DeliveryFailure::Permanent("x".into())));
        assert_eq!(
            h.svc.send_test_notification(u(1), true).await.unwrap(),
            TestOutcome::NeedsAttention(DeliveryFailureCode::Other)
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
    #[ignore = "needs TEST_POSTGRES_URL"]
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
            AccountsError::Store("deadlock detected at 1234567".into()),
        ];
        for e in all {
            let m = e.user_message();
            assert!(
                !m.contains("Store") && !m.contains("deadlock") && !m.contains("Identity("),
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

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn discord_workspace_lookup_never_creates_a_workspace() {
        use kernel::DiscordWorkspaces;
        let h = harness().await;
        assert_eq!(h.store.workspace_of(u(9)).await, None);
        // Still none: the lookup did not create one.
        assert_eq!(h.store.discord_workspace(u(9)).await.unwrap(), None);
        let made = h.svc.discord_actor(u(9)).await.unwrap();
        assert_eq!(h.store.workspace_of(u(9)).await, Some(made));
        assert_eq!(h.store.workspace_of(u(8)).await, None);
    }
}
