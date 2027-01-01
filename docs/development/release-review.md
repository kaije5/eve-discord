# MVP release review (Phase 8)

> **Historical record of the Rust MVP (2026-12-16).** The `cargo`, `cargo audit` and crate-graph methods below were run on the Rust build, which was retired in G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)). They are not current procedures; the current gates are in [release](../operations/release.md) and [testing](testing.md).

Authoritative record of the Phase 8 reviews required by [master prompt](../product/master-prompt.md) §28. Reviewed on 2026-12-16 on branch `feat/phase-8-final-review`, starting from `ac7bbe2` (PR #8 merged). The reviews read code and ran tools. They do not replace the live checks listed in [project status](../project-status.md), which are still blocked on credentials.

Severity: **Important** means a person using or operating the release would be harmed or misled, and it is fixed in this phase with a test. **Minor** is recorded and not blocking.

## Architecture against ADRs
Method: the internal `path` dependencies of every `Cargo.toml`, a search of domain, model and service files for adapter types (`sqlx`, `serenity`, `poise`, `redis`), and the status line of each ADR.

- No module depends on another module. `accounts`, `market-alerts` and `market-data` depend only on `kernel` and platform crates (ADR 0003).
- `modules/*/src/{domain,model,service}.rs` import no Discord, Redis or SQLite types.
- Cross-module calls go through `kernel` ports wired in `apps/companion/src/wiring.rs`. The new `UserDataEraser` port follows the `ActiveAlertCount` pattern ([ADR 0025](../adr/0025-account-deletion-across-modules.md)). [Adding modules](adding-modules.md) now requires new modules with per-user data to register an eraser.
- **Minor, fixed:** ten ADR status lines said "not yet implemented" or omitted the implementing phase (0002, 0003, 0008, 0009, 0014, 0016, 0020, 0021, 0022, 0025). Updated.

## Security
Method: `cargo audit`, a review of every `expose_secret()` call, `Debug` derives on types that hold secrets, interaction handlers and the container image.

- `cargo audit` (advisory database as of 2026-12-16, 381 crates): **no vulnerabilities**. One warning: `chrono 0.4.46` is unmaintained (RUSTSEC-2026-0543), pulled in by the vendored `serenity` ([ADR 0019](../adr/0019-vendored-serenity.md)). **Minor**: no fixed version exists. Revisit when serenity drops `chrono`.
- `expose_secret()` appears only where a secret is handed to a library: the Discord client, the Redis client, the SSO token request and the PKCE verifier stored for the login. Redis connection errors name only the failure kind. Structs that derive `Debug` hold secrets as `SecretString`, which prints redacted.
- Every component press is authorized against the presser. Account buttons use `custom_id::authorize`. Alert notification buttons carry only an event id, and `sent_alert(user, event)` checks ownership (`notification_rejects_mismatched_event_owner`). Commands act only on the caller's id.
- Account deletion threats were added to the [threat model](../security/threat-model.md).
- Container: non-root UID 10001, read-only root filesystem under Compose, all capabilities dropped, `no-new-privileges`. **Minor, fixed:** the image gave the app user all of `/app` instead of only `/app/data`. `compose-smoke.sh` now checks the owners.

## Code quality
Method: workspace lints, a search for exemptions, placeholders and dead code.

- `clippy::unwrap_used` and `clippy::expect_used` are denied for the workspace. The only exemptions are test modules.
- No `todo!`, `unimplemented!`, `TODO` or `FIXME` in production code, and no `allow(dead_code)` outside test kits.
- Errors are typed with `thiserror` throughout. No crate depends on `anyhow`.

## Database correctness
Method: pool settings, transaction scope around network calls, indexes for the new queries, migration history.

- WAL, `synchronous = NORMAL` and foreign keys are enabled in `crates/platform-storage/src/pool.rs`. Writes use `BEGIN IMMEDIATE`.
- ISK is stored as integer hundredths and times as UTC milliseconds.
- No transaction is held across a network call. The alert eraser releases demand holders between its two transactions. Notification delivery claims the attempt, then sends outside the transaction.
- Migrations 0001–0010 are unchanged. Phase 8 adds none.
- **Minor, fixed:** the first version of the eraser filtered crossings by `owner_id`, which has no index. It now reaches them through the owner's alert ids (`ix_market_alerts_alerts_owner`, then `ix_market_alerts_events_alert`).

## Worker reliability
Method: every `Job` type and its registration.

- Job types: `SyncStaticData`, `FetchMarketOrders`, `FetchMarketHistory`, `MarketSnapshotUpdated`, `MarketBaselineUpdated`, `EvaluateMarketAlerts`, `SendNotification`, `RunRetention`. Each is typed and versioned, and registered with `WorkerOptions`. A missing timeout falls back to the configured default (`supervisor.rs`, `unwrap_or(self.cfg.default_timeout)`). The concurrency limit defaults to 4.
- Idempotency comes from the outbox unique key and the durable completion guards ([ADR 0024](../adr/0024-durable-completion-guards.md)). Retry classes come from `ErrorCategory`.
- Account deletion is not a job. It runs inside the command, and each step can be repeated ([ADR 0025](../adr/0025-account-deletion-across-modules.md)).

## Discord compliance
- No gateway intents are requested (`GatewayIntents::empty()`).
- Every slash command runs the shared rate check, then defers ephemerally. Component presses are deferred ephemerally and replied to with mentions disabled and text capped at 1,000 characters.
- `50278` and `50007` are permanent and never retried (`permanent_codes_are_never_retryable`, `app_uninstalled_sets_needs_attention_and_is_not_retried`).
- Command names and descriptions are checked against Discord limits in tests. Twelve commands: six account commands (now including `/eve-delete-account`) and six alert commands.
- **Blocked:** registration, DMs, buttons and the `50278`/`50007` responses have not been observed against Discord (see project status).

## ESI compliance
- Every request carries `User-Agent` and `X-Compatibility-Date` (`sends_user_agent_and_compat_date`). Conditional requests use `If-None-Match`, and `Expires` schedules the next fetch. `420`/`429` and the error-limit headers are handled. Polling is shared per market (`two_owners_share_one_market_one_collection_and_each_gets_their_own_message`).
- **Important, fixed:** in production the application accepted the generic default user agent `eve-companion/<version>`. ESI asks for a contact address and may ban generic agents ([ESI research](../research/eve-esi.md)). Production start-up now fails unless the user agent contains an email address or an `http(s)://` URL (`production_requires_an_esi_user_agent_with_a_contact`).
- **Blocked:** sustained behavior against the real ESI is not measured (see [testing](testing.md#capacity-and-recovery-measurements)).

## Documentation
- `bash scripts/check-docs.sh` passes.
- Deletion is documented in [data retention](../security/data-retention.md#account-deletion), [Discord integration](../integrations/discord.md), [MVP scope](../product/mvp-scope.md), [user stories](../product/user-stories.md) and [acceptance criteria](../product/acceptance-criteria.md).
- Configuration changes (`.env` handling, the production user agent) are in [configuration](../operations/configuration.md). Signal handling and the health check port are in [deployment](../operations/deployment.md).

## Final whole-branch review
A separate reviewer read the whole branch after the reviews above.
- **Important, fixed:** deleting an account while one of its messages was being sent made that job fail and retry once, because recording the result found no row. A missing alert between the two reads of a job's data failed the same way. Both now end the job without error (`erasing_during_a_send_ends_the_job_without_error`, `an_alert_erased_between_the_two_reads_of_load_ends_the_job`, both seen failing first). Two sentences in [data retention](../security/data-retention.md#account-deletion) that overstated the guarantees were corrected.
- **Minor, recorded:** an alert created at the same moment as a deletion can leave its market held until the next restart. Also: a misplaced doc comment in `config/mod.rs`; the user-agent check accepts any `@`; the health check always connects to `127.0.0.1`.

## Not reviewed
- Behavior against live Discord and EVE services, and a real-credential Compose run. They need the owner's credentials (see project status).
- Production-sized load. Only the simulated measurement in [testing](testing.md#capacity-and-recovery-measurements) exists.
