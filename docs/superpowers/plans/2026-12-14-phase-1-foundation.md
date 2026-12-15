# EVE Companion Phase 1 (Foundation) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A buildable, linted, tested Cargo workspace with typed fail-fast configuration, structured logging, a gracefully shutting-down HTTP server with `/healthz`, a documentation tree with ADRs and `AGENTS.md`, and CI that gates all of it.

**Architecture:** Cargo workspace with `apps/companion` (composition root, config, HTTP) and `crates/observability` (tracing setup). `crates/kernel` and the platform crates arrive in Phase 2. Configuration lives in the app for now; each platform crate takes ownership of its own section when it appears.

**Tech Stack:** Rust 1.99.1 stable, Tokio 1.54.2, Axum 0.8.9, serde, figment 0.10.19 + dotenvy 0.15.7, secrecy 0.10.3, tracing 0.1.45 / tracing-subscriber 0.3.24, thiserror 2.0.21, tokio-util, tower (tests). Versions and MSRVs: `docs/research/rust-dependencies.md`.

**Spec:** `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` (approved). Source requirements: `docs/product/master-prompt.md` §18-§22, §27-§28 (Phase 1), §23, §33.

## Global Constraints
- Rust only for application logic; shell, SQL, config and CI definitions are allowed (§4.1).
- Stable toolchain pinned in `rust-toolchain.toml` to `1.99.1`; commit `Cargo.lock`; CI builds with `--locked`.
- Modules never depend on each other; domain and application layers stay free of Discord, Redis and SQLite types.
- No `unwrap()` or `expect()` in production paths unless the invariant is justified in a comment (§23).
- Configuration fails fast on missing or invalid values; no insecure production defaults; never commit real secrets (§21).
- Secrets never appear in logs, `Debug` output, errors, fixtures or docs (§16). Secret config values use `secrecy::SecretString`.
- Timestamps UTC. Sources of time are injectable in later phases; do not call the wall clock in domain logic.
- CI commands: `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features`, `cargo build --workspace --release --locked` (§27).
- Redis is never exposed publicly; the Compose file is Phase 7, not here.
- Commands in `docs/`, `AGENTS.md` and `.env.example` use placeholders only.

## Review Focus
1. Empty-string environment variables (`EVE_COMPANION__X=`): treated as missing, with an error naming the variable, never as a valid empty value.
2. HTTP bind address already in use: returns a clear error and non-zero exit, no panic.
3. `SIGTERM` or Ctrl-C arriving before the server is fully started, or while a request is in flight: process exits within the shutdown timeout, in-flight request completes.
4. A secret in the config value passes through `Debug`, `Display`, `tracing` fields or a validation error message: none may contain it.
5. Invalid `log_level` string, or production environment with an `http://` public base URL, or an encryption key that is not 32 bytes of base64: rejected at startup with a message that names the field.

---

### Task 1: Workspace scaffold and quality gates

**Files:**
- Create: `Cargo.toml` (workspace, `resolver = "3"`, `[workspace.package] rust-version = "1.94"`, `[workspace.lints]`), `rust-toolchain.toml`, `rustfmt.toml`, `.gitignore`, `crates/observability/{Cargo.toml,src/lib.rs}`, `apps/companion/{Cargo.toml,src/main.rs,src/lib.rs}`
- Modify: `docs/research/rust-dependencies.md` (append "Phase 1 compile check")

**Interfaces:**
- Produces: workspace members `apps/companion` (package `companion`, lib + bin) and `crates/observability` (package `observability`). Shared dependency versions in `[workspace.dependencies]`.

- [x] **Step 1: Write `rust-toolchain.toml` (channel `1.99.1`, components `rustfmt`, `clippy`) and the workspace manifest.** Workspace lints: `unsafe_code = "forbid"`, clippy `unwrap_used = "deny"`, `expect_used = "deny"` (tests may `#![allow]` them locally).
- [x] **Step 2: Create both crates with a placeholder `pub fn crate_name() -> &'static str` in each lib and a test asserting it.** Run: `cargo test --workspace`. Expected: 2 passed.
- [x] **Step 3: Run the four CI commands locally.** Expected: all exit 0.
- [x] **Step 4: Record `cargo tree -d` output for the Phase 1 dependency set in `docs/research/rust-dependencies.md` under "Phase 1 compile check".** Duplicates are listed with a note; no duplicate `serenity` or TLS stack is expected yet.
- [x] **Step 5: `.gitignore` covers `target/`, `.env`, `*.db`, `*.db-wal`, `*.db-shm`, `spikes/*/target/`, `spikes/*/.env`.** Verify `git status` shows no ignored artifacts.
- [x] **Step 6: Commit** `scaffold cargo workspace and quality gates`.

### Task 2: Documentation skeleton and docs check

**Files:**
- Create: `scripts/check-docs.sh`, `docs/README.md`, every file in the tree of `docs/product/master-prompt.md` §19 that does not exist yet (`docs/product/{vision,requirements,mvp-scope,user-stories,acceptance-criteria}.md`, `docs/architecture/*.md`, `docs/integrations/*.md`, `docs/security/*.md`, `docs/operations/*.md`, `docs/development/*.md`, `docs/adr/.gitkeep`), `docs/project-status.md`
- Modify: none (existing `docs/research/*` and `docs/superpowers/*` stay)

**Interfaces:**
- Produces: `scripts/check-docs.sh` exits non-zero if any §19 file is missing, any doc lacks a `# ` title, or any `docs/adr/NNNN-*.md` lacks the headings `## Status`, `## Context`, `## Decision`, `## Alternatives`, `## Trade-offs`, `## Consequences`, `## Reconsider when`. Task 4 and CI rely on it.

- [x] **Step 1: Write `scripts/check-docs.sh` first.** Run it: Expected FAIL listing the missing files.
- [x] **Step 2: Create each missing doc.** Each file has a title, one sentence on what it is the single authoritative source for (§19: "one authoritative location per concern"), and `Status: planned, filled in Phase N` naming the phase from §28 that owns it. No placeholder prose beyond that.
- [x] **Step 3: `docs/README.md` lists every doc by area, links the research files and `docs/product/master-prompt.md`, and states the rule that behavior changes update docs in the same change.**
- [x] **Step 4: `docs/project-status.md` implements §33:** completed phases (Phase 0 done except listed live items), current phase, pending tasks, blockers, decisions (link design doc §6 and §10), test results, known defects, remaining validation (copy the "Live verification needed" lists from the research docs), external configuration requirements (Discord test app, EVE developer app, Tailscale Funnel port).
- [x] **Step 5: Run `scripts/check-docs.sh`.** Expected: exit 0, prints `docs ok`.
- [x] **Step 6: Commit** `add documentation skeleton and docs check`.

### Task 3: AGENTS.md and repository policy files

**Files:**
- Create: `AGENTS.md`, `CONTRIBUTING.md`, `SECURITY.md`, `CHANGELOG.md`, `.github/pull_request_template.md`
- Modify: `README.md` (project description, how to build and test, link to `docs/README.md`)

**Interfaces:**
- Consumes: `scripts/check-docs.sh` (Task 2).

- [x] **Step 1: Extend `scripts/check-docs.sh` to require `AGENTS.md` headings** `## Project purpose`, `## Architectural boundaries`, `## Repository structure`, `## Approved technology stack`, `## Development commands`, `## Testing requirements`, `## Documentation requirements`, `## Security constraints`, `## Dependency management`, `## Database migrations`, `## Worker requirements`, `## Error handling`, `## Code review`, `## Definition of done` (the §20 list). Run: Expected FAIL.
- [x] **Step 2: Write `AGENTS.md`** with those sections. It must state: read the specs, the design doc and relevant ADRs before changing architecture; update docs with behavior changes; no new infrastructure without an ADR; never bypass tests or weaken acceptance criteria; the CI commands from Global Constraints; modules never depend on each other.
- [x] **Step 3: `SECURITY.md`** states how to report a vulnerability privately and never to put secrets in issues; `CONTRIBUTING.md` points to `AGENTS.md` and the CI commands; `CHANGELOG.md` starts with an `Unreleased` section.
- [x] **Step 4: Run `scripts/check-docs.sh`.** Expected: exit 0.
- [x] **Step 5: Commit** `add agent instructions and repository policies`.

### Task 4: Architecture Decision Records

**Files:**
- Create: `docs/adr/0000-template.md`, `docs/adr/0001-*.md` through `0016-*.md`
- Test: `scripts/check-docs.sh` (ADR heading check from Task 2)

**Interfaces:**
- Consumes: ADR heading rule from Task 2.

- [x] **Step 1: Confirm the check fails on a deliberately incomplete `0001`** (create it with only a title), then proceed.
- [x] **Step 2: Write the template and one ADR per decision in §19 of the master prompt, in that order:** Rust and Tokio; modular monolith; workspace boundaries (module-per-use-case, design §5); SQLite as source of truth; Redis for cache and jobs; Redis Streams; transactional outbox; market subscription deduplication; historical average calculation; alert threshold semantics; worker concurrency; OAuth credential retention; Discord notification delivery (DM-first, fallback deferred, error codes `50278` and `50007`); database retention; observability; deployment topology (Compose, Tailscale Funnel). Each cites the research doc or design section that justifies it and fills all seven headings; ADRs for decisions not yet implemented say so in `## Status` (`Accepted, not yet implemented`).
- [x] **Step 3: Run `scripts/check-docs.sh`.** Expected: exit 0.
- [x] **Step 4: Commit** `add architecture decision records`.

### Task 5: Structured logging

**Files:**
- Create: `crates/observability/src/logging.rs`
- Modify: `crates/observability/src/lib.rs`, `crates/observability/Cargo.toml`, `docs/operations/observability.md`
- Test: `crates/observability/tests/logging.rs`

**Interfaces:**
- Produces: `pub enum LogFormat { Json, Pretty }` (in `observability`, re-used by app config), `pub fn init_tracing(level: &str, format: LogFormat) -> Result<(), InitError>`, `pub fn parse_level(level: &str) -> Result<tracing::Level, InitError>`, `InitError` (thiserror).
- Consumed by: Task 6 (`AppSection.log_format: observability::LogFormat`) and Task 7.

- [x] **Step 1: Write failing tests:** `parse_level_accepts_standard_levels_case_insensitively`, `parse_level_rejects_unknown`, `json_format_emits_one_json_object_per_event_with_level_and_message` (capture output through a test writer with `tracing_subscriber::fmt().with_writer`, assert it parses as JSON with keys `level`, `fields.message`, `target`), `init_twice_returns_error_not_panic`.
- [x] **Step 2: Run:** `cargo test -p observability`. Expected: FAIL.
- [x] **Step 3: Implement with `tracing-subscriber` (`json` and `env-filter` features).** `init_tracing` uses `try_init` and maps failure to `InitError::AlreadyInitialized`.
- [x] **Step 4: Run tests.** Expected: PASS.
- [x] **Step 5: Document the required log context fields (job ID, correlation ID, worker type, attempt, duration, ESI endpoint category, result classification — §22) and the redaction rule in `docs/operations/observability.md`; metrics and health semantics stay "planned, Phase 7".**
- [x] **Step 6: Commit** `add structured logging setup`.

### Task 6: Typed configuration

**Files:**
- Create: `apps/companion/src/config/mod.rs` (plus one file per section: `app.rs`, `discord.rs`, `eve.rs`, `database.rs`, `redis.rs`, `workers.rs`, `market.rs`, `security.rs`), `apps/companion/src/config/error.rs`, `.env.example`
- Modify: `apps/companion/src/lib.rs` (`pub mod config;`), `apps/companion/Cargo.toml`, `docs/operations/configuration.md`
- Test: `apps/companion/tests/config.rs`

**Interfaces:**
- Consumes: `observability::LogFormat` (Task 5; add `observability` as a dependency of `companion`).
- Produces:
  - `pub struct AppConfig { pub app: AppSection, pub discord: DiscordSection, pub eve: EveSection, pub database: DatabaseSection, pub redis: RedisSection, pub workers: WorkersSection, pub market: MarketSection, pub security: SecuritySection }`
  - `AppConfig::load() -> Result<AppConfig, ConfigError>` (process environment, optional `.env` via dotenvy) and `AppConfig::from_pairs<I: IntoIterator<Item=(String, String)>>(pairs: I) -> Result<AppConfig, ConfigError>` (used by tests; same validation).
  - `ConfigError` (`thiserror`) variants: `Missing { key: String }`, `Invalid { key: String, reason: String }`. Messages name the key, never the value.
  - `AppSection { environment: Environment /* Development|Test|Production */, bind_addr: SocketAddr, public_base_url: Url, log_format: LogFormat /* Json|Pretty */, log_level: String, shutdown_timeout: Duration }`
  - `SecuritySection { encryption_key: SecretBox32 /* 32 bytes, from base64 */, oauth_state_ttl: Duration }`; secrets use `secrecy` types whose `Debug` prints `[REDACTED]`.
- Environment variable form: `EVE_COMPANION__<SECTION>__<KEY>` (uppercase, double underscore separators).
- Spec defaults (must be exact): default region `10000002` (The Forge); supported historical periods `[7, 14, 30, 90]` days; alert cooldown 30 minutes; retention: snapshots 30 days, history 365 days, job executions 14 days, alert and notification events 90 days; shutdown timeout 30 s; OAuth state TTL 10 minutes; bind address `127.0.0.1:8080`.
- Required, no default: `discord.application_id`, `discord.bot_token`, `eve.client_id`, `eve.client_secret`, `eve.redirect_uri`, `app.public_base_url`, `security.encryption_key`, `redis.url`.

- [x] **Step 1: Write failing tests in `apps/companion/tests/config.rs`:**
  - `defaults_applied_with_only_required_keys` asserts every spec default above.
  - `missing_required_key_names_the_key` for each required key.
  - `empty_string_is_treated_as_missing`.
  - `invalid_log_level_is_rejected` (`"loud"`), valid ones `trace|debug|info|warn|error`.
  - `production_requires_https_public_base_url`; `development_allows_http`.
  - `encryption_key_must_be_32_bytes_base64` (31 bytes, 33 bytes, not base64 all rejected).
  - `bind_addr_must_parse`; `durations_must_be_positive`.
  - `debug_output_never_contains_secrets` builds a config with sentinel secrets and asserts `format!("{cfg:?}")` and every `ConfigError` message contain none of them.
  - `env_example_parses`: loading `.env.example` values (copied into pairs by the test) with the placeholder secrets replaced by valid fake ones yields `Ok`.
- [x] **Step 2: Run:** `cargo test -p companion --test config`. Expected: FAIL (module missing).
- [x] **Step 3: Implement sections and loaders.** Use figment's `Env` provider for typed coercion, then post-validate (cross-field rules above). Secrets deserialize into `SecretString`; the key into a 32-byte wrapper that zeroizes on drop.
- [x] **Step 4: Run the same tests.** Expected: PASS.
- [x] **Step 5: Write `.env.example`** documenting every key with a comment and placeholder values (no real secret, key placeholder obviously invalid). Update `docs/operations/configuration.md` as the authoritative key reference (name, type, default, required, example).
- [x] **Step 6: Run the CI commands and `scripts/check-docs.sh`.** Expected: exit 0.
- [x] **Step 7: Commit** `add typed configuration with fail-fast validation`.

### Task 7: Application startup, `/healthz` and graceful shutdown

**Files:**
- Create: `apps/companion/src/http.rs`, `apps/companion/src/shutdown.rs`, `apps/companion/src/error.rs`
- Modify: `apps/companion/src/main.rs`, `apps/companion/src/lib.rs`, `apps/companion/Cargo.toml`, `docs/architecture/overview.md`, `docs/operations/observability.md`
- Test: `apps/companion/tests/http.rs`

**Interfaces:**
- Consumes: `AppConfig` (Task 6), `observability::init_tracing` (Task 5).
- Produces:
  - `pub fn router() -> axum::Router` with `GET /healthz` → `200` body `ok` (liveness only; process is running, does not check Redis, SQLite or upstream APIs).
  - `pub async fn serve(listener: tokio::net::TcpListener, shutdown: tokio_util::sync::CancellationToken, grace: Duration) -> Result<(), RunError>`.
  - `pub async fn bind(addr: SocketAddr) -> Result<TcpListener, RunError>`; `RunError::Bind { addr: SocketAddr, source: std::io::Error }`, `RunError::Serve(std::io::Error)`.
  - `pub fn spawn_signal_listener(token: CancellationToken)` cancels the token on `SIGTERM` or Ctrl-C.
  - `main` returns `ExitCode`: `0` on clean shutdown, non-zero with a logged error on config, bind or serve failure.

- [x] **Step 1: Write failing tests in `apps/companion/tests/http.rs`:**
  - `healthz_returns_200_ok` (Tower `oneshot`).
  - `serve_returns_ok_after_token_cancelled` (bind port 0, cancel, assert `serve` completes within 2 s).
  - `in_flight_request_completes_during_shutdown` (add a test-only slow route to a router built in the test; start a request, cancel, assert the response still arrives, and `serve` returns after it).
  - `serve_stops_after_grace_when_request_hangs` (hanging route with `grace = 200ms`; assert `serve` returns within 1 s).
  - `bind_error_when_port_in_use` (bind a listener first, `bind` the same address, assert `RunError::Bind` with the address).
  - `cancel_before_serve_starts_returns_ok_immediately`.
- [x] **Step 2: Run:** `cargo test -p companion --test http`. Expected: FAIL.
- [x] **Step 3: Implement.** Use axum's `with_graceful_shutdown` and a `tokio::time::timeout` of `grace` around the drain; no real sleeps in tests beyond the bounded waits above.
- [x] **Step 4: Wire `main`:** load config → `init_tracing` → bind → signal listener → `serve`. Log startup (environment, bind address; never secrets) and shutdown.
- [x] **Step 5: Smoke test by hand:** run with the `.env.example` values copied and filled with fake secrets; `curl -s localhost:8080/healthz` prints `ok`; send `SIGTERM`; the process exits `0` within the timeout. Record the commands and result in the task report.
- [x] **Step 6: Run the CI commands.** Expected: exit 0.
- [x] **Step 7: Commit** `add http server with health endpoint and graceful shutdown`.

### Task 8: CI workflows and container build

**Files:**
- Create: `.github/workflows/ci.yml`, `Dockerfile`, `.dockerignore`, `docs/development/getting-started.md` content, `docs/development/testing.md` content
- Modify: `docs/operations/deployment.md` (image build and non-root notes only; Compose is Phase 7)

**Interfaces:**
- Consumes: the four CI commands (Global Constraints), `scripts/check-docs.sh`.

- [x] **Step 1: Write `.github/workflows/ci.yml`** triggered on `push` to `main` and on `pull_request` with `permissions: contents: read`, no secrets, jobs: `fmt`, `clippy`, `test` (with a `redis:7` service container exposed to the job, `REDIS_URL` set; unused until Phase 2), `build` (`--locked --release`), `docs` (`scripts/check-docs.sh`), `audit` (`cargo audit` via `rustsec/audit-check` or an installed `cargo-audit`), `docker` (build only, no push). Cache `~/.cargo` and `target/` keyed on `Cargo.lock`.
- [x] **Step 2: Write the multi-stage `Dockerfile`:** builder on `rust:1.99.1`, runtime on a pinned minimal Debian slim tag, non-root user, `HEALTHCHECK` against `/healthz`, `STOPSIGNAL SIGTERM`, no embedded secrets, exposes `8080`. Explicit image tags, no `latest`.
- [x] **Step 3: Validate offline:** run `actionlint` on the workflow if installed (otherwise parse it with `python3 -c 'import yaml,sys;yaml.safe_load(open(sys.argv[1]))' .github/workflows/ci.yml`), and `podman build -t eve-companion:dev .` (this host's `docker` is podman). Expected: build succeeds; `podman run --rm eve-companion:dev id -u` prints a non-zero UID.
- [x] **Step 4: Run the container with fake env values and check `/healthz`.** Record the result. If the build is impossible on this host, record that as "blocked: not verified" in `docs/project-status.md` instead of claiming it passed.
- [x] **Step 5: Fill `getting-started.md` (toolchain, commands, `.env`) and `testing.md` (test layers, how to run Redis for integration tests).**
- [x] **Step 6: Commit** `add ci workflow and container build`.

### Task 9: Phase 1 acceptance

**Files:**
- Modify: `docs/project-status.md`, `docs/superpowers/plans/2026-12-14-phase-1-foundation.md` (check off steps)

- [x] **Step 1: From a clean checkout (`git clone . /tmp/p1check`, scratchpad directory), run the four CI commands plus `scripts/check-docs.sh`.** Expected: all exit 0.
- [x] **Step 2: Walk the Phase 1 bullets of master prompt §28** (documentation, ADRs, `AGENTS.md`, workspace, code-quality standards, CI, typed configuration, startup and shutdown) and mark each done with the task that delivers it, or list it as a blocker.
- [x] **Step 3: Update `docs/project-status.md`:** Phase 1 complete or blocked, test counts from the actual run, remaining validation.
- [x] **Step 4: Request a code review of the whole phase (superpowers:requesting-code-review), fix findings, re-run Step 1.**
- [x] **Step 5: Commit** `complete phase 1 acceptance`.

---

## Roadmap (one plan per phase, written when its predecessor is done)
| Plan | Phase | Scope | Entry criteria |
|---|---|---|---|
| 2 | Persistence and workers (done 2026-12-15, plan `2026-12-15-phase-2-persistence-and-workers.md`) | `kernel` (money-free primitives, `Clock`, error categories, `JobEnvelope`, `Module` trait, ports), `platform-storage` (migrations, WAL, outbox), `platform-jobs` (Redis Streams, scheduler, leases, retries, DLQ, supervisor, outbox dispatcher); each crate takes its config section from the app | Phase 1 accepted; Redis available locally or via CI service |
| 3 | Discord and EVE auth (plan `2026-12-15-phase-3-discord-and-eve-auth.md`) | `platform-discord`, `platform-eve` SSO, `modules/accounts`, `/eve-login`, `/eve-logout`, `/eve-profile`, `/eve-test-notification`, `/eve-help`; resolve the SSO unknowns in `docs/research/eve-sso.md`; Funnel callback on port 10000 | Plan 2 done; EVE developer app registered with the Funnel callback URL |
| 4 | Market intelligence (plan `2026-12-15-phase-4-market-intelligence.md`) | SDE import, autocomplete, ESI client (limits, ETag, pagination), orders and history collection, `Isk` money type, shared subscriptions, demand-driven scheduling | Plan 3 done; `docs/architecture/market-data.md` price rules written |
| 5 | Alert engine | `modules/market-alerts` domain: both alert types, scope selector, state machine, cooldown, hysteresis, concurrency-safe evaluation, management commands | Plan 4 done |
| 6 | Notifications | formatting, DM delivery via `NotificationSink`, failure classification, "needs attention" state, action buttons; guild fallback deferred | Plan 5 done |
| 7 | Operations | metrics, `/readyz`, `/metrics`, retention worker, backup and restore, Compose with AOF, failure-injection and performance tests, deployment docs | Plan 6 done |
| 8 | Review and release | architecture, security, DB, worker, Discord and ESI compliance reviews; final verification report | Plan 7 done |
