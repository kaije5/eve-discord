# Acceptance criteria

Authoritative source for the MVP acceptance criteria and their verification evidence. The criteria are the list in master prompt section 30 (`docs/product/master-prompt.md`); this file records each one's evidence as phases deliver. Nothing is marked verified without a test run or a live check recorded here.

Evidence classes: **Test** (automated, run), **Live** (checked against the real service), **Doc**, **Not yet**.

| Area | Criterion (short form) | Evidence |
|---|---|---|
| Engineering | Formatting, clippy, unit and integration tests pass | Test: Phase 1 (33 tests), CI definition not yet run on GitHub |
| Engineering | Docker image builds | Test: built with podman, Phase 1 |
| Engineering | Docker Compose starts with valid configuration | Compose project, Redis, data volume, non-root user and read-only files verified by `scripts/compose-smoke.sh`; the application's HTTP checks need real Discord credentials and were not run |
| Engineering | Architecture documentation matches the implementation | Doc: reviewed at each phase |
| Security | Secrets never logged; config errors never echo values | Test: Phase 1 configuration tests |
| Security | OAuth secrets are protected | Test: `errors_and_debug_never_contain_secret_code_or_token`, `response_never_contains_code_state_or_secret`, Phase 1 configuration tests |
| Security | Stored credentials encrypted when retained | Doc: nothing is retained (ADR 0012); encryption deferred until a feature retains credentials |
| Security | Secrets are not committed; logs redact sensitive values | Doc and Test: `.env.example` placeholders only, `secrecy` types, Phase 1 redaction tests |
| Security | User resource ownership is enforced | Test: `authorize_rejects_other_user`, `state_for_user_a_never_links_to_user_b`, `character_linked_to_another_user_conflicts` (market ownership: Phase 5) |
| Security | Input is validated | Test: `state_longer_than_128_bytes_is_400_without_touching_the_store`, `discord_id_above_i64_max_is_rejected_before_sql`, `rejects_sub_wrong_shape`, scope parsing tests in `apps/companion/tests/config.rs` |
| Security | External requests respect documented API policies | Test: `exchange_sends_basic_auth_with_standard_base64_and_verifier`, `unknown_kid_hammering_does_not_refetch_every_time` (ESI: Phase 4) |
| Discord and authentication | Users can install the application in supported contexts | Test: `apply_contexts_sets_user_and_guild_install_and_all_three_interaction_contexts`; Live: not yet |
| Discord and authentication | Global slash commands are registered correctly | Test: `registration_is_global_unless_a_dev_guild_is_set`; Live: not yet |
| Discord and authentication | Users can connect an EVE character | Test: `login_end_to_end_with_mock_eve_and_real_sqlite`, `complete_login_links_character_for_the_state_user`; Live: not yet |
| Discord and authentication | OAuth callbacks are securely validated | Test: `replayed_callback_second_time_is_400`, `unknown_state_is_400`, `rejects_alg_none`, `rejects_expired`, `rejects_audience_without_eve_online` and the threat model table |
| Discord and authentication | Users can disconnect their character | Test: `logout_unlinks_reports_count_and_is_idempotent`, `unlink_all_removes_characters_but_keeps_user_consent_and_unrelated_tables` |
| Discord and authentication | Users cannot access another user's configuration | Test: `authorize_rejects_other_user`, `a_denied_press_reveals_nothing_about_the_owner` |
| Discord and authentication | Notification delivery capabilities are documented and tested | Doc: `docs/integrations/discord.md`; Test: `delivered_sets_ok_and_records_consent`, `app_uninstalled_sets_needs_attention_and_is_not_retried`, `transient_failure_changes_no_state`, `second_test_within_60s_is_refused_without_calling_sink`; Live: DM behavior from the Phase 0 spike, Phase 3 live check not yet |
| Discord and authentication | Unsupported notification scenarios have a supported fallback | Doc and Test: needs attention state shown in `/eve-profile`, cleared by `successful_test_after_needs_attention_clears_it` |
| Market functionality | Market data is collected once per region and item and shared | Test: `thousand_acquires_then_releases_remove_schedules_only_at_zero`, `acquire_twice_keeps_one_subscription_and_one_schedule_pair`, `subscribed_market_is_collected_and_release_stops_all_requests` |
| Market functionality | A partial or inconsistent fetch never becomes a snapshot | Test: `partial_fetch_error_keeps_old_snapshot_and_is_transient` (collector: `failed_fetch_keeps_old_snapshot_and_is_transient`), `discards_when_last_modified_differs_between_pages` |
| Market functionality | Prices follow the documented rules; a missing price is never zero | Test: aggregate and baseline unit and property tests in `modules/market-data/src/domain`, `empty_market_stores_unavailable_observation` |
| Market functionality | Historical averages are volume weighted over complete UTC days | Test: `upserts_days_and_computes_baseline_per_period`, `baseline_uses_complete_days_only`, `gap_days_are_skipped` |
| Market functionality | ESI rate limits and cache headers are respected | Test: rate budget tests in `platform-eve`, `rate_limited_returns_retry_after`, `not_modified_only_touches_timestamps_and_emits_no_event`, `early_fire_before_expires_is_skipped`; Live: `LIVE_ESI=1` results in `docs/project-status.md` |
| Market functionality | Item, region and station autocomplete reads only SQLite | Test: catalog search tests in `modules/market-data/src/catalog` |
| Market functionality | Alerts, cooldowns, notifications | Test: service and evaluator tests and `apps/companion/tests/alerts_e2e.rs` (Phase 5), `notification_*` delivery tests (Phase 6); Live: not yet |
| Worker functionality | Typed jobs, retries, leases, idempotency, dead letters, Redis loss | Test: `crates/platform-jobs/tests` (including `acceptance.rs` failure injection) and, for Redis loss with unfinished work, `crates/platform-storage/tests/outbox.rs` recovery tests and `redis_loss_after_the_commit_and_after_the_send_neither_loses_nor_repeats_work` in `apps/companion/tests/operations_e2e.rs` |
| Persistence | SQLite is the source of truth, migrations are forward-only, retention is bounded | Test: `crates/platform-storage/tests` (migrations, outbox, executions, retention, backup), retention tests in `apps/companion/tests/retention.rs` |
| Operations | Health, readiness and metrics | Test: `apps/companion/tests/http.rs`, `runtime.rs`, metric rendering tests in `crates/observability` and `apps/companion/src/metrics.rs` |
| Operations | Backup, verified restore and disaster recovery | Test: `scripts/compose-smoke.sh` (PostgreSQL backup and restore); Doc: `docs/operations/backup-restore.md`, `disaster-recovery.md`; Drill: `DRILL=1 bash scripts/restore.sh` of a production `pg_dump` into a throw-away database (2026-12-20), production recovery after a real loss unverified |
| Operations | Stated targets (1,000 users, 10,000 alerts, 1,000 markets) | Measured once with a mocked ESI and Discord sink (`apps/companion/tests/load.rs`, results in `docs/development/testing.md#capacity-and-recovery-measurements`); not a capacity promise |
| Operations | Account deletion | Test: `delete_account_*` and `delete_user_*` in `modules/accounts`, `erase_user_*`, `delivery_of_an_erased_event_ends_without_retry` and `erasing_during_a_send_ends_the_job_without_error` in `modules/market-alerts`, `account_deletion_removes_user_data_and_stops_collection` in `apps/companion/tests/operations_e2e.rs`; Live: `/eve-delete-account` not yet run against Discord. Backups keep data until they expire |

Section 30 also requires that live verification needing unavailable credentials is reported as incomplete, never as passed.
