# EVE Companion Phase 3 (Discord and EVE Authentication) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A running Discord app (user-install and guild-install, global slash commands) where a user links an EVE character through EVE SSO (`/eve-login`, `/eve-logout`, `/eve-profile`), opts in to private DMs and verifies delivery (`/eve-test-notification`), and reads help (`/eve-help`). All state lives in SQLite (accounts) and Redis (short-lived login state).

**Architecture:** Three new crates. `platform-eve` is the SSO client (PKCE, metadata, code exchange, JWT validation) and hides `reqwest` and `jsonwebtoken`. `platform-discord` runs Poise/Serenity, classifies DM failures and implements the `NotificationSink` port. `modules/accounts` holds the use cases behind small ports (domain and application know no Discord, Redis or HTTP types), a SQLite adapter, an Axum callback route and the Poise commands. `kernel` gains three ports (`OneTimeStore`, `NotificationSink`, `ActiveAlertCount`); `platform-jobs` gains the Redis implementation of `OneTimeStore`. `apps/companion` wires everything. No refresh token is kept (ADR 0012), so nothing needs the encryption key yet.

**Tech Stack:** poise 0.7.1 + serenity 0.12.5 (compiled in the Phase 0 spike), reqwest 0.13.5 (`rustls`, `json`, no OpenSSL), jsonwebtoken 12.0.0, sha2 (PKCE S256), base64, rand 0.10.5, axum 0.8.9, secrecy 0.10.3. Dev: wiremock 0.6.5. Versions and risks: `docs/research/rust-dependencies.md`.

**Spec:** `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` §5, §5.1, §6 (OAuth credentials, Notification transport), §10 (Identity and consent, Needs attention). Source requirements: `docs/product/master-prompt.md` §7.1, §7.2, §8.7, §8.8, §16, §17 (Delivery failures), §21, §28 Phase 3, §30 (Discord and authentication, Security). Research: `docs/research/eve-sso.md`, `docs/research/discord-platform.md`.

## Global Constraints
- Phase 1 and 2 Global Constraints still hold (stable `1.99.1`, `--locked`, no `unwrap`/`expect` in production paths, secrets only as `secrecy` types, injected `Clock`, no `sleep` in tests, docs updated in the task that changes behavior, `bash scripts/check-docs.sh` green).
- Boundary change recorded in ADR 0018 (Task 1): `reqwest` is imported only by `platform-eve` (and by `platform-discord` through serenity); `poise`/`serenity` only by `platform-discord` and by a module's `discord` adapter folder; `sqlx` only by `platform-storage` and by a module's `sqlite` adapter folder; `redis` stays in `platform-jobs`. Module `domain` and `application` code imports none of them. Modules never depend on each other.
- Login is OAuth authorization code with `client_secret_basic` plus PKCE S256 (assumed supported; verified in Task 12). The token request uses standard Base64 for HTTP Basic (RFC 7617).
- OAuth state: at least 128 bits from the OS RNG, stored in Redis with TTL `SECURITY__OAUTH_STATE_TTL_SECS` (default 600), consumed atomically (single use), bound to the requesting Discord user. State and PKCE verifier are never logged.
- JWT rules (`docs/research/eve-sso.md`): signature from the JWKS key chosen by `kid`, algorithm pinned to RS256 (reject `none` and HMAC), issuer one of `login.eveonline.com`, `https://login.eveonline.com`, `https://login.eveonline.com/`, `exp` required and in the future, `aud` an array containing our `client_id` **and** `"EVE Online"`, `sub` matching `CHARACTER:EVE:<digits>` with the id in `1..=i64::MAX`. Endpoints come from the metadata document (cached 1 h), not hardcoded beyond the issuer base URL. JWKS cached 5 min, refetched once on an unknown `kid`.
- Scopes: `EVE__SCOPES` (space separated, default empty = identity only). Request no scope the code does not need. The access token and any refresh token are discarded after identity validation; neither is stored, logged or held in a `Debug`-printable type.
- The callback path is the path of `EVE__REDIRECT_URI`. Invalid, expired or replayed state returns `400` before any call to EVE.
- Discord: errors `50278` and `50007` are permanent (never retried). Replies containing account data are ephemeral. Every component interaction re-checks that the actor is the user the action was created for; a component id is never proof of authorization (§8.8). Commands use install contexts `Guild` and `User` and interaction contexts `Guild`, `BotDm`, `PrivateChannel`.
- The schema allows several linked characters per Discord user; commands expose one primary character. A character belongs to at most one Discord user.
- Command rate limit: `SECURITY__COMMAND_RATE_LIMIT_PER_MINUTE` per Discord user (existing key). Test notifications: at most one send per user per 60 s.
- Live tests (real Discord, real EVE) are `#[ignore]`d, opt-in through environment variables, and never run in CI.

## Review Focus
1. Callback with a missing, unknown, expired or replayed `state`, or a missing `code`: `400`, no request to EVE, no link written, and the reply names no internals (Tasks 2, 7).
2. A hostile or broken token: wrong `aud`, missing `"EVE Online"`, issuer variants, `alg: none`, HS256, expired, unknown `kid`, `sub` not `CHARACTER:EVE:<digits>`, id above `i64::MAX`, truncated JWT: all rejected, none linked (Task 5).
3. EVE token or JWKS endpoint down, slow, `5xx` or returning garbage: an actionable failure page, state already consumed so the user starts over, no response body or secret in the page or logs (Tasks 5, 7).
4. A button pressed by a different Discord user than the one who ran the command, or after its message expired: denied, no state change (Task 9).
5. A character already linked to another Discord user, the same character linked twice by the same user, a Discord id above `i64::MAX`: no overwrite, idempotent relink, checked conversion (Tasks 3, 6).
6. DM test hits `50278` or `50007`, a transient failure, or is repeated within 60 s: permanent codes set "needs attention" and are never retried, transient failures change no state, repeats are refused without contacting Discord, success clears the state (Tasks 6, 8).
7. Login-CSRF: a victim opens an attacker's authorization link, so the victim's character links to the attacker's Discord account. The link carries no privilege (identity only); the callback page names the Discord account being linked and the threat model documents it (Tasks 7, 11).

---

### Task 1: ADR 0018 and kernel ports

**Files:**
- Create: `docs/adr/0018-phase-3-adapters-and-ports.md`, `crates/kernel/src/ports.rs`
- Modify: `crates/kernel/src/lib.rs`, `docs/architecture/dependency-graph.md`, `docs/architecture/component-model.md`, `docs/development/adding-modules.md`, `AGENTS.md` (only if its boundary wording contradicts the ADR)

**Interfaces:**
- Produces in `kernel` (re-exported from `lib.rs`; futures are `futures_util::future::BoxFuture<'_, _>`):
  - `pub struct PortError { pub category: ErrorCategory, pub message: String }` (`thiserror`, `Display` prints `message`; `PortError::new(category, message)`).
  - `pub trait OneTimeStore: Send + Sync { fn put(&self, key: &str, value: &str, ttl: Duration) -> BoxFuture<'_, Result<bool, PortError>>; fn take(&self, key: &str) -> BoxFuture<'_, Result<Option<String>, PortError>>; }` (`put` is set-if-absent and returns `false` when the key exists; `take` reads and deletes atomically).
  - `pub struct DirectMessage { pub title: String, pub body: String }`.
  - `pub enum DeliveryFailure { AppUninstalled, Blocked, RateLimited { retry_after: Option<Duration> }, Transient(String), Permanent(String) }` with `fn is_permanent(&self) -> bool` (true for `AppUninstalled`, `Blocked`, `Permanent`) and `fn retry_class(&self) -> RetryClass`.
  - `pub trait NotificationSink: Send + Sync { fn send_direct(&self, user: DiscordUserId, message: &DirectMessage) -> BoxFuture<'_, Result<(), DeliveryFailure>>; }`.
  - `pub trait ActiveAlertCount: Send + Sync { fn active_alerts(&self, user: DiscordUserId) -> BoxFuture<'_, Result<u32, PortError>>; }`.

- [ ] **Step 1: Write failing tests** in `ports.rs`: `permanent_codes_are_never_retryable` (`AppUninstalled`, `Blocked`, `Permanent("x")` give `is_permanent() == true` and `RetryClass::Permanent`; `Transient` gives `RetryClass::Transient`; `RateLimited` keeps `retry_after`), `port_error_displays_message_only`.
- [ ] **Step 2: Run** `cargo test -p kernel ports`. Expected: FAIL (items not defined).
- [ ] **Step 3: Implement** the types in `ports.rs`.
- [ ] **Step 4: Write ADR 0018** (all sections from `0000-template.md`). Decisions: the boundary rules in Global Constraints; Poise types are used by module adapters instead of a second command abstraction (alternative: a `CommandSpec` layer in `kernel`, rejected as speculative); `OneTimeStore` lives in `kernel` and its Redis implementation in `platform-jobs` because that crate owns `RedisPool` (alternative: a new `platform-redis` crate; reconsider when a third consumer appears); `ActiveAlertCount` is a port so `/eve-profile` works before alerts exist. Update the three docs listed and add `platform-eve`, `platform-discord` and `modules/accounts` to the Mermaid graph in `dependency-graph.md`.
- [ ] **Step 5: Run** `cargo test -p kernel`, the four CI commands and `bash scripts/check-docs.sh`. Expected: pass.
- [ ] **Step 6: Commit** `add kernel ports and ADR 0018`.

### Task 2: Redis `OneTimeStore`

**Files:**
- Create: `crates/platform-jobs/src/ephemeral.rs`
- Modify: `crates/platform-jobs/src/lib.rs`, `crates/platform-jobs/src/keys.rs`, `docs/architecture/redis.md`

**Interfaces:**
- Consumes: `RedisPool`, `Keys` (Phase 2), `kernel::OneTimeStore`.
- Produces: `pub struct RedisOneTimeStore` with `pub fn new(pool: RedisPool, keys: Keys) -> Self`, implementing `OneTimeStore`. `Keys` gains `pub fn ephemeral(&self, key: &str) -> String` giving `{namespace}:tmp:{key}`.

- [ ] **Step 1: Write failing tests** (Redis integration, random namespace, `REDIS_URL` required): `put_is_set_if_absent` (second `put` on the same key returns `false`, value unchanged), `take_returns_value_once` (second `take` is `None`), `concurrent_takes_yield_exactly_one_winner` (16 tasks `take` one key; exactly one `Some`), `put_sets_a_ttl` (right after `put`, `PTTL` is positive and at most the requested TTL; no sleep), `keys_are_namespaced`.
- [ ] **Step 2: Run** `REDIS_URL=redis://127.0.0.1:6379 cargo test -p platform-jobs ephemeral`. Expected: FAIL (module missing).
- [ ] **Step 3: Implement** with `SET key value NX PX ttl` for `put` and `GETDEL` for `take` (Redis 6.2+; CI uses 7.4).
- [ ] **Step 4: Run** the same command. Expected: pass. Update `redis.md` with the `tmp:` prefix and the TTL rule.
- [ ] **Step 5: Commit** `add Redis one-time store`.

### Task 3: `modules/accounts` scaffold, schema and SQLite store

**Files:**
- Create: `modules/accounts/Cargo.toml`, `modules/accounts/src/{lib.rs,domain.rs,ports.rs,sqlite.rs}`, `migrations/0003_accounts.sql`
- Modify: `Cargo.toml` (members), `docs/architecture/database.md`, `docs/architecture/domain-model.md`

**Interfaces:**
- Consumes: `platform_storage::Database`, `kernel` ids and `UnixMillis`.
- Produces:
  - Tables: `accounts_users(discord_user_id INTEGER PRIMARY KEY, created_at INTEGER NOT NULL, consent_at INTEGER, delivery_state TEXT NOT NULL DEFAULT 'unknown' CHECK (delivery_state IN ('unknown','ok','needs_attention')), delivery_code TEXT, delivery_checked_at INTEGER, last_test_at INTEGER)`; `accounts_characters(character_id INTEGER PRIMARY KEY, discord_user_id INTEGER NOT NULL REFERENCES accounts_users(discord_user_id), character_name TEXT NOT NULL, is_primary INTEGER NOT NULL CHECK (is_primary IN (0,1)), linked_at INTEGER NOT NULL)` with a partial unique index allowing one primary per user.
  - Domain (`domain.rs`): `pub struct LinkedCharacter { pub character_id: EveCharacterId, pub name: String, pub is_primary: bool, pub linked_at: UnixMillis }`; `pub enum DeliveryFailureCode { AppUninstalled, Blocked, Other }`; `pub enum DeliveryState { Unknown, Ok, NeedsAttention(DeliveryFailureCode) }`; `pub struct UserRecord { pub user: DiscordUserId, pub created_at: UnixMillis, pub consent_at: Option<UnixMillis>, pub delivery: DeliveryState, pub last_test_at: Option<UnixMillis> }`.
  - Port (`ports.rs`, `BoxFuture` methods, error `AccountsStoreError { Conflict, Storage(String) }`): `trait AccountStore: Send + Sync` with `link_character(user, character, name: &str, now) -> Result<LinkResult, _>`, `unlink_all(user) -> Result<u32, _>`, `characters(user) -> Result<Vec<LinkedCharacter>, _>`, `user(user) -> Result<Option<UserRecord>, _>`, `record_consent(user, now)`, `record_delivery(user, state: DeliveryState, now)`, `set_last_test(user, now)`; `pub enum LinkResult { Linked, AlreadyLinked }`.
  - `pub struct SqliteAccountStore` (`new(Database)`) implements `AccountStore`.

- [ ] **Step 1: Write failing tests** (temp-dir SQLite, `ManualClock`): `first_link_creates_user_and_primary_character`; `relinking_same_character_is_idempotent` (returns `AlreadyLinked`, name refreshed, `linked_at` kept); `character_linked_to_another_user_conflicts` (`Conflict`, owner unchanged); `second_character_is_not_primary`; `unlink_all_removes_characters_but_keeps_user_consent_and_unrelated_tables` (a row in a scratch table created by the test survives); `discord_id_above_i64_max_is_rejected_before_sql` (`1<<63`); `record_delivery_round_trips_each_state`; `migration_0003_applies_after_0002`.
- [ ] **Step 2: Run** `cargo test -p accounts`. Expected: FAIL (crate missing).
- [ ] **Step 3: Implement** the migration, domain, port and store. `link_character` runs in one `BEGIN IMMEDIATE` transaction (conflict check, upsert, primary choice); ids go through `to_db`.
- [ ] **Step 4: Run** `cargo test -p accounts`, then the four CI commands. Expected: pass. Document both tables in `database.md`.
- [ ] **Step 5: Commit** `add accounts schema and SQLite store`.

### Task 4: `platform-eve` metadata, PKCE and authorization URL

**Files:**
- Create: `crates/platform-eve/Cargo.toml`, `crates/platform-eve/src/{lib.rs,config.rs,pkce.rs,metadata.rs,error.rs}`
- Modify: `Cargo.toml` (members; workspace deps `reqwest` with `default-features = false, features = ["rustls", "json"]`, `jsonwebtoken`, `sha2`; dev `wiremock`), `docs/research/rust-dependencies.md`

**Interfaces:**
- Consumes: `kernel::{Clock, ErrorCategory}`.
- Produces:
  - `pub struct SsoConfig { pub client_id: String, pub client_secret: SecretString, pub redirect_uri: Url, pub scopes: Vec<String>, pub base_url: Url /* https://login.eveonline.com */, pub timeout: Duration, pub user_agent: String }` (`Debug` prints no secret).
  - `pub struct Pkce { pub verifier: SecretString, pub challenge: String }`, `Pkce::generate() -> Pkce` (verifier: 32 OS-random bytes, base64url without padding, 43 chars; challenge: base64url(SHA-256(verifier))), `pub fn challenge_for(verifier: &str) -> String`.
  - `pub fn random_state() -> String` (32 OS-random bytes, base64url, no padding).
  - `pub struct SsoClient` with `pub fn new(config: SsoConfig, clock: Arc<dyn Clock>) -> Result<SsoClient, SsoError>` and `pub async fn authorize_url(&self, state: &str, challenge: &str) -> Result<Url, SsoError>`.
  - `pub enum SsoError { Transport(String), Metadata(String), TokenRejected { status: u16 }, InvalidToken(&'static str), Jwks(String) }` with `pub fn category(&self) -> ErrorCategory` and `pub fn user_message(&self) -> &'static str`; `Display` holds no response body or secret.

- [ ] **Step 1: Write failing tests**: `pkce_challenge_matches_rfc7636_vector` (verifier `dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk` gives challenge `E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM`); `verifier_is_43_url_safe_chars_and_unique`; `state_has_at_least_128_bits`; with wiremock serving the metadata document: `authorize_url_uses_metadata_endpoint_and_required_params` (`response_type=code`, `client_id`, `redirect_uri`, `scope` joined by a space and omitted when empty, `state`, `code_challenge`, `code_challenge_method=S256`); `metadata_is_cached_for_one_hour` (one request for two calls; a second request after `ManualClock` advances 61 min); `metadata_without_authorize_endpoint_is_rejected`; `metadata_without_s256_support_is_rejected`; `metadata_issuer_mismatch_is_rejected`; `sso_config_debug_hides_secret`.
- [ ] **Step 2: Run** `cargo test -p platform-eve`. Expected: FAIL (crate missing).
- [ ] **Step 3: Implement.** Fetch `{base_url}/.well-known/oauth-authorization-server`; send the configured `User-Agent`; set the client timeout.
- [ ] **Step 4: Run** `cargo test -p platform-eve`, the four CI commands and `cargo tree -d --workspace`. Expected: pass; record any duplicate TLS or HTTP stack in `rust-dependencies.md` and fix it before continuing.
- [ ] **Step 5: Commit** `add EVE SSO metadata, PKCE and authorization URL`.

### Task 5: `platform-eve` code exchange and JWT validation

**Files:**
- Create: `crates/platform-eve/src/{token.rs,jwks.rs}`
- Modify: `crates/platform-eve/src/lib.rs`, `docs/research/rust-dependencies.md`

**Interfaces:**
- Consumes: Task 4 types.
- Produces: `pub struct VerifiedIdentity { pub character_id: EveCharacterId, pub character_name: String, pub scopes: Vec<String> }` and `pub async fn exchange_code(&self, code: &str, verifier: &SecretString) -> Result<VerifiedIdentity, SsoError>` on `SsoClient`. The token response is parsed into a private struct holding only `access_token`; the refresh token is never deserialized.

- [ ] **Step 1: Write failing tests** with a wiremock EVE and an RSA key pair generated inside the tests (no key committed): `exchange_sends_basic_auth_with_standard_base64_and_verifier` (assert `Authorization: Basic <STANDARD base64 of id:secret>`, form `grant_type=authorization_code`, `code`, `code_verifier`, `redirect_uri`); `valid_token_yields_identity` (name from `name`; scopes from `scp` as a string, an array or absent); then one test per rejection, each asserting `SsoError::InvalidToken`: `rejects_audience_without_client_id`, `rejects_audience_without_eve_online`, `rejects_unknown_issuer`, `accepts_all_three_issuer_forms`, `rejects_alg_none`, `rejects_hs256_signed_with_public_key_bytes`, `rejects_expired`, `rejects_missing_exp`, `rejects_sub_wrong_shape` (`CHARACTER:EVE:abc`, `CHARACTER:EVE:`, `USER:EVE:1`, `CHARACTER:EVE:0`, `CHARACTER:EVE:9223372036854775808`), `rejects_bad_signature`, `rejects_truncated_jwt`; `unknown_kid_refetches_jwks_once_then_rejects` (two JWKS requests in total); `jwks_is_cached_for_five_minutes`; `token_endpoint_5xx_is_transient` (`category() == TransientInfra`); `token_endpoint_400_is_token_rejected_and_permanent`; `garbage_body_is_upstream_protocol`; `errors_and_debug_never_contain_secret_code_or_token` (format every error with `{}` and `{:?}`; assert the client secret, the code and the JWT are absent).
- [ ] **Step 2: Run** `cargo test -p platform-eve`. Expected: FAIL.
- [ ] **Step 3: Implement** the exchange and validation with `jsonwebtoken::Validation` pinned to `[Algorithm::RS256]`, `set_audience(&[client_id, "EVE Online"])` plus an explicit post-check that both are present, required claims `exp`, `sub`, `iss`; check the issuer manually against the three forms. Pick the `jsonwebtoken` crypto-backend feature so no second crypto or TLS stack arrives; record the choice in `rust-dependencies.md`.
- [ ] **Step 4: Run** `cargo test -p platform-eve` and the CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add EVE code exchange and JWT validation`.

### Task 6: Accounts application service

**Files:**
- Create: `modules/accounts/src/{service.rs,error.rs,rate_limit.rs}`
- Modify: `modules/accounts/src/{ports.rs,lib.rs}`

**Interfaces:**
- Consumes: `AccountStore` (Task 3), `kernel::{OneTimeStore, NotificationSink, ActiveAlertCount, Clock}`.
- Produces:
  - Ports: `trait IdentityProvider: Send + Sync { fn authorize_url(&self, state: &str, challenge: &str) -> BoxFuture<'_, Result<Url, AccountsError>>; fn exchange(&self, code: &str, verifier: &SecretString) -> BoxFuture<'_, Result<IdentityClaim, AccountsError>>; }` with `pub struct IdentityClaim { pub character_id: EveCharacterId, pub name: String }`; `trait LoginSecrets: Send + Sync { fn state(&self) -> String; fn pkce(&self) -> (SecretString, String); }` (verifier, challenge) so tests are deterministic.
  - `pub struct AccountsService` with `new(store, one_time, identity, secrets, sink, alerts, clock, config: AccountsConfig { state_ttl: Duration, rate_limit_per_minute: u32 })` and:
    - `begin_login(&self, user: DiscordUserId) -> Result<Url, AccountsError>` (stores JSON `{user, verifier}` under `login:{state}` with `state_ttl`; rate limited).
    - `complete_login(&self, state: &str, code: &str) -> Result<LinkOutcome, AccountsError>`; `pub struct LinkOutcome { pub user: DiscordUserId, pub character_id: EveCharacterId, pub name: String, pub newly_linked: bool }`.
    - `logout(&self, user: DiscordUserId) -> Result<u32, AccountsError>` (characters unlinked).
    - `profile(&self, user: DiscordUserId) -> Result<Profile, AccountsError>`; `pub struct Profile { pub user: DiscordUserId, pub character: Option<LinkedCharacter>, pub delivery: DeliveryState, pub consent_at: Option<UnixMillis>, pub active_alerts: u32, pub member_since: Option<UnixMillis> }`. A failing `ActiveAlertCount` degrades to `0` with a `tracing::warn!`.
    - `send_test_notification(&self, user: DiscordUserId, consent: bool) -> Result<TestOutcome, AccountsError>`; `pub enum TestOutcome { Delivered, NeedsAttention(DeliveryFailureCode), TransientFailure }`.
  - `pub enum AccountsError { RateLimited, InvalidOrExpiredLogin, CharacterOwnedByAnotherUser, ConsentRequired, TestTooSoon { retry_in: Duration }, Identity(ErrorCategory), Store(String) }` with `user_message(&self) -> String` (actionable, no internals) and `category(&self) -> ErrorCategory`.
  - `pub struct RateLimiter` (fixed one-minute window per `DiscordUserId`, driven by `Clock`, bounded map that drops idle entries).

- [ ] **Step 1: Write failing tests** (in-memory fakes for every port, `ManualClock`): `begin_login_stores_bound_state_with_ttl_and_returns_url`; `complete_login_links_character_for_the_state_user`; `state_is_single_use` (second `complete_login` gives `InvalidOrExpiredLogin` and the identity fake is called once); `unknown_state_never_calls_identity`; `state_for_user_a_never_links_to_user_b`; `character_owned_by_another_user_is_refused_and_not_overwritten`; `relink_same_character_reports_not_new`; `identity_failure_after_state_consumed_requires_new_login`; `logout_unlinks_reports_count_and_is_idempotent` (second call returns 0); `profile_for_unknown_user_is_empty_not_error`; `profile_survives_alert_count_failure`; `test_notification_requires_consent_flag` (`consent=false` gives `ConsentRequired`, sink not called); `delivered_sets_ok_and_records_consent`; `app_uninstalled_sets_needs_attention_and_is_not_retried` (sink called once); `blocked_sets_needs_attention`; `transient_failure_changes_no_state`; `second_test_within_60s_is_refused_without_calling_sink`; `successful_test_after_needs_attention_clears_it`; `rate_limiter_allows_n_then_refuses_then_resets_next_minute`; proptest `rate_limiter_never_exceeds_limit_per_window`; `user_messages_contain_no_long_digit_runs_and_no_internal_text` (every variant: no run of 6+ digits, no `Store(`).
- [ ] **Step 2: Run** `cargo test -p accounts`. Expected: FAIL.
- [ ] **Step 3: Implement.** Order in `complete_login`: `take` state (atomic), parse, `exchange`, `link_character`. Order in `send_test_notification`: rate limit, consent flag, 60 s guard from `last_test_at`, `record_consent`, `set_last_test`, send, record result.
- [ ] **Step 4: Run** `cargo test -p accounts` and CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add accounts application service`.

### Task 7: OAuth callback route and `platform-eve` adapter

**Files:**
- Create: `modules/accounts/src/{http.rs,eve_adapter.rs}`
- Modify: `modules/accounts/src/lib.rs`, `modules/accounts/Cargo.toml` (`axum`, `platform-eve`), `apps/companion/src/http.rs` (`pub fn router_with(extra: Router) -> Router`; `router()` calls it with `Router::new()`)

**Interfaces:**
- Produces: `pub fn callback_router(service: Arc<AccountsService>, path: &str) -> Router` (GET `path`, query `code`, `state`, `error`, `error_description`); `pub struct EveIdentityProvider` wrapping `platform_eve::SsoClient` and implementing `IdentityProvider`; `pub struct OsLoginSecrets` implementing `LoginSecrets` through `platform_eve::{Pkce, random_state}`.
- Response contract: success `200` HTML naming the character and "Discord account <numeric id>"; failure `400` (bad or missing state or code, `error=access_denied`) or `502` (EVE unreachable or token invalid) with the `user_message()`. Every response carries `Content-Type: text/html; charset=utf-8`, `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'`. Values are HTML-escaped. The page never echoes `code`, `state` or the EVE error text.

- [ ] **Step 1: Write failing tests** (`tower::ServiceExt::oneshot`, fakes, plus one wiremock EVE end-to-end case): `missing_state_is_400_and_never_calls_identity`; `unknown_state_is_400`; `replayed_callback_second_time_is_400`; `missing_code_is_400`; `state_longer_than_128_bytes_is_400_without_touching_the_store`; `access_denied_from_eve_is_400_and_consumes_state`; `success_links_and_shows_name_escaped` (name `<script>x</script>` appears escaped); `identity_5xx_is_502_with_actionable_text_and_no_body`; `security_headers_present_on_every_response`; `response_never_contains_code_state_or_secret`; `end_to_end_with_wiremock_eve_and_real_sqlite` (begin_login, follow the state to the callback, assert the row in SQLite); `callback_path_follows_redirect_uri_path`.
- [ ] **Step 2: Run** `cargo test -p accounts http`. Expected: FAIL.
- [ ] **Step 3: Implement** the handler, the adapter (map `SsoError::category()` to `AccountsError::Identity`) and `router_with`.
- [ ] **Step 4: Run** `cargo test --workspace --all-features` (with `REDIS_URL`) and CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add OAuth callback route`.

### Task 8: `platform-discord` delivery, limits and command contexts

**Files:**
- Create: `crates/platform-discord/Cargo.toml`, `crates/platform-discord/src/{lib.rs,delivery.rs,contexts.rs}`
- Modify: `Cargo.toml` (members; workspace deps `poise`, `serenity` pinned to the spike versions), `docs/research/rust-dependencies.md`, `docs/integrations/discord.md`

**Interfaces:**
- Consumes: `kernel::{NotificationSink, DeliveryFailure, DirectMessage, DiscordUserId}`.
- Produces:
  - `pub fn classify_send_failure(http_status: Option<u16>, discord_code: Option<u32>, retry_after: Option<Duration>) -> DeliveryFailure` (`50278` gives `AppUninstalled`, `50007` gives `Blocked`, `429` gives `RateLimited`, other `4xx` gives `Permanent`, `5xx` or no status gives `Transient`).
  - `pub struct DiscordDirectSink` with `pub fn new(http: Arc<serenity::http::Http>) -> Self`, implementing `NotificationSink` (create the DM channel, send one embed; an error at either step goes through `classify_send_failure`; one attempt only, no retry inside).
  - `pub fn apply_contexts<D, E>(command: poise::Command<D, E>) -> poise::Command<D, E>` setting install contexts `Guild`, `User` and interaction contexts `Guild`, `BotDm`, `PrivateChannel`.
  - `pub fn ephemeral_reply(text: &str) -> poise::CreateReply` (ephemeral, empty `allowed_mentions`).

- [ ] **Step 1: Write failing tests**: `code_50278_is_app_uninstalled`, `code_50007_is_blocked`, `permanent_codes_win_over_status` (403 with 50278), `429_keeps_retry_after`, `unknown_403_is_permanent`, `500_and_missing_status_are_transient`, `apply_contexts_sets_user_and_guild_install_and_all_three_interaction_contexts` (assert the poise command fields), `ephemeral_reply_suppresses_mentions`.
- [ ] **Step 2: Run** `cargo test -p platform-discord`. Expected: FAIL.
- [ ] **Step 3: Implement.** Extract the HTTP status and Discord JSON error code from `serenity::Error::Http` (`ErrorResponse`).
- [ ] **Step 4: Run** `cargo test -p platform-discord`, CI commands and `cargo tree -d --workspace` (serenity and reqwest must share one TLS stack; if two appear, align features and record the result). Expected: pass.
- [ ] **Step 5: Commit** `add Discord delivery and command contexts`.

### Task 9: Account commands with interaction authorization

**Files:**
- Create: `modules/accounts/src/discord/{mod.rs,commands.rs,custom_id.rs,render.rs}`
- Modify: `modules/accounts/Cargo.toml` (`platform-discord`, `poise`), `modules/accounts/src/lib.rs`, `docs/development/adding-commands.md`, `docs/integrations/discord.md`

**Interfaces:**
- Consumes: `AccountsService` (Task 6), `platform_discord::{apply_contexts, ephemeral_reply}`.
- Produces:
  - `pub struct BotData { pub accounts: Arc<AccountsService> }`, `pub type Error = Box<dyn std::error::Error + Send + Sync>`, `pub fn commands() -> Vec<poise::Command<BotData, Error>>` returning `eve-login`, `eve-logout`, `eve-profile`, `eve-test-notification`, `eve-help`, each through `apply_contexts`.
  - `custom_id.rs`: `pub enum Action { ConfirmLogout, ConfirmTest, CancelTest }`, `pub fn encode(action: Action, owner: DiscordUserId, nonce: &str) -> String` (`acct:{action}:{owner}:{nonce}`, at most 100 chars), `pub fn authorize(custom_id: &str, actor: DiscordUserId) -> Result<Action, Denied>` (`Denied::Malformed | WrongUser | UnknownAction`).
  - `render.rs`: pure functions returning plain structs (`ReplyText { title: String, lines: Vec<String>, buttons: Vec<ButtonSpec> }`) for login, logout confirmation and result, profile, test result and help, so tests need no Discord.

- [ ] **Step 1: Write failing tests**: `encode_then_authorize_round_trips_for_owner`; `authorize_rejects_other_user`; `authorize_rejects_malformed_unknown_and_oversized_ids` (empty, wrong prefix, non-numeric owner, owner above `u64::MAX`, 101 chars); `custom_id_is_at_most_100_chars`; `commands_have_the_five_names_and_descriptions_within_discord_limits` (names 1-32, descriptions 1-100); `all_commands_apply_contexts`; `profile_render_never_includes_token_secret_state_or_verifier_words`; `profile_shows_needs_attention_with_the_reason_and_how_to_clear_it`; `login_render_says_link_is_private_and_expires_in_minutes`; `help_lists_every_command_in_commands` (derived from `commands()` so it cannot drift); `test_notification_render_explains_blocked_and_uninstalled_fixes`.
- [ ] **Step 2: Run** `cargo test -p accounts discord`. Expected: FAIL.
- [ ] **Step 3: Implement.** Every command: `ctx.defer_ephemeral()` first, take the user id from the interaction (never from an argument), map `AccountsError::user_message()` to an ephemeral reply, log the error category but not upstream bodies. `/eve-logout` and `/eve-test-notification` show a confirmation button and wait with `serenity::ComponentInteractionCollector` filtered by the invoker with a 60 s timeout; the handler calls `custom_id::authorize` with the **actual** `interaction.user.id` before acting; an expired or denied press changes nothing and answers ephemerally. The test-notification confirmation states what will be sent and that this enables notifications.
- [ ] **Step 4: Run** `cargo test -p accounts` and CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add account slash commands`.

### Task 10: Discord service and composition root

**Files:**
- Create: `crates/platform-discord/src/service.rs`, `apps/companion/src/accounts.rs`
- Modify: `crates/platform-discord/src/lib.rs`, `apps/companion/src/{runtime.rs,lib.rs}`, `apps/companion/src/config/{eve.rs,mod.rs}` (`KNOWN_KEYS`), `apps/companion/Cargo.toml`, `.env.example`, `docs/operations/configuration.md`, `docs/operations/deployment.md`

**Interfaces:**
- Produces:
  - `EveSection.scopes: Vec<String>` from `EVE__SCOPES` (space separated; each scope matches `^[A-Za-z0-9._-]+$`; at most 20; empty allowed).
  - `platform_discord::DiscordService<D, E>` with `pub async fn connect(token: &SecretString, application_id: u64, commands: Vec<poise::Command<D, E>>, dev_guild: Option<u64>, data: D) -> Result<Self, DiscordError>`, `pub async fn run(self, shutdown: CancellationToken) -> Result<(), DiscordError>` and `pub fn http(&self) -> Arc<serenity::http::Http>`. Registration is global (`poise::builtins::register_globally`), or in the dev guild when configured. Gateway intents are non-privileged and minimal (`GatewayIntents::empty()`).
  - `apps/companion/src/accounts.rs`: `pub fn build_accounts(...)` composes `SqliteAccountStore`, `RedisOneTimeStore`, `EveIdentityProvider`, `OsLoginSecrets`, `DiscordDirectSink` and `ZeroAlerts` (an `ActiveAlertCount` returning `0` until Phase 5).
  - `runtime::start` runs the Discord service as a front service beside HTTP and the supervisor (same `cancel_when_done` coordination) and merges `callback_router` through `http::router_with`. A trait seam `DiscordRunner` lets tests inject a fake. Start-up fails fast, naming `Discord`, when login or command registration fails.

- [ ] **Step 1: Write failing tests**: config: `scopes_default_to_empty`, `scopes_are_split_on_whitespace`, `invalid_scope_is_rejected_naming_the_key`, `more_than_20_scopes_is_rejected`, `unknown_key_is_still_rejected`; runtime: `callback_route_is_served_on_the_configured_path`, `discord_failure_stops_the_other_services_and_names_discord`, `start_fails_fast_when_discord_login_fails_naming_discord`, `shutdown_stops_the_discord_service`.
- [ ] **Step 2: Run** `cargo test -p companion`. Expected: FAIL.
- [ ] **Step 3: Implement.** `ZeroAlerts` is replaced in Phase 5. Update `.env.example` (`EVE_COMPANION__EVE__SCOPES=`) and the configuration table.
- [ ] **Step 4: Run** `cargo test --workspace --all-features` (with `REDIS_URL`), the four CI commands, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`. Expected: pass. Rebuild the container image and confirm `/healthz` still answers.
- [ ] **Step 5: Commit** `wire Discord service and accounts into the app`.

### Task 11: Security and integration documentation

**Files:**
- Modify: `docs/security/{authentication.md,threat-model.md,secrets-management.md,data-retention.md}` (unlink and deletion behavior only), `docs/integrations/{eve-sso.md,discord.md}`, `docs/development/adding-modules.md`, `docs/adr/0012-oauth-credential-retention.md` (status line), `docs/product/acceptance-criteria.md`

- [ ] **Step 1: Write the documents.** `authentication.md`: the twelve steps of §16 as built, state and PKCE handling, JWT rules, scope policy, what is and is not stored. `threat-model.md`: assets, trust boundaries (Discord, EVE, Funnel, Redis, SQLite), threats with mitigation and proving test (replay, state fixation, login-CSRF from Review Focus 7, forged JWT, component spoofing, rate abuse, secret leakage, callback flooding). `secrets-management.md`: which secrets exist, that the encryption key stays unused until a feature retains credentials, rotation plan. `data-retention.md`: `/eve-logout` removes character links and keeps consent and delivery state; nothing else is deleted. Integration docs: endpoints, install and interaction contexts, error codes, user-visible behavior of each command. Map each §30 "Discord and authentication" and "Security" bullet to its test in `acceptance-criteria.md`.
- [ ] **Step 2: Run** `bash scripts/check-docs.sh`. Expected: pass, and no document still says "planned, filled in Phase 3".
- [ ] **Step 3: Commit** `document Phase 3 security and integrations`.

### Task 12: Live verification and Phase 3 acceptance (owner-gated)

**Entry criteria (external, from the owner):** EVE developer app registered with the Funnel callback URL (`https://hacktop.halfmoon-justitia.ts.net:10000/auth/callback` unless changed), Discord test application and bot token, Funnel configured on port 10000 and pointing at the app's bind address. Without these, stop and record the blocker in `docs/project-status.md`; do not mark live items verified.

**Files:**
- Create: `crates/platform-eve/tests/live_sso.rs`, `modules/accounts/tests/live_discord.rs` (both `#[ignore]`, opt-in via `LIVE_EVE=1` and `LIVE_DISCORD=1`)
- Modify: `docs/research/eve-sso.md`, `docs/research/discord-platform.md`, `docs/project-status.md`, `docs/integrations/eve-sso.md`

- [ ] **Step 1: Run the live SSO checklist** against the real app and record each result as **Live** in `eve-sso.md`: (1) PKCE S256 together with a client secret accepted; (2) zero-scope login accepted, and if not, set `EVE__SCOPES=publicData` and record it; (3) refresh token present in the response and discarded; (4) actual `iss`, `aud`, `exp` and access-token lifetime; (5) JWKS `alg` (resolve the HS256 metadata conflict); (6) whether a `http://localhost` redirect works for development; (7) revoke request format (informational: nothing is retained, so `/eve-logout` does not call it). If a rule in Global Constraints proves wrong, change the code with a failing test first, then the docs.
- [ ] **Step 2: Run the live Discord checklist** by hand and record results: commands appear globally; user-install in a DM and in a guild without the bot; `/eve-login` end to end; `/eve-profile`; `/eve-test-notification` delivered; the DM test with "DMs from apps" confirmed **off** (closes the open item in `discord-platform.md`); uninstall gives `50278` and `needs_attention`; block gives `50007`; reinstall then test clears the state; another user pressing the button is denied; `/eve-logout` removes the link.
- [ ] **Step 3: Run the full verification**: the four CI commands, `bash scripts/check-docs.sh`, `cargo test --workspace --all-features` with `REDIS_URL`, container build and run. Record counts per area and what was not verified in `docs/project-status.md`; set the Phase 3 row to "Implemented, awaiting review".
- [ ] **Step 4: Commit** `record Phase 3 live verification and status`.
