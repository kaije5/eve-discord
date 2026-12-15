# Acceptance criteria

Authoritative source for the MVP acceptance criteria and their verification evidence. The criteria are the list in master prompt section 30 (`docs/product/master-prompt.md`); this file records each one's evidence as phases deliver. Nothing is marked verified without a test run or a live check recorded here.

Evidence classes: **Test** (automated, run), **Live** (checked against the real service), **Doc**, **Not yet**.

| Area | Criterion (short form) | Evidence |
|---|---|---|
| Engineering | Formatting, clippy, unit and integration tests pass | Test: Phase 1 (33 tests), CI definition not yet run on GitHub |
| Engineering | Docker image builds | Test: built with podman, Phase 1 |
| Engineering | Docker Compose starts with valid configuration | Not yet (Phase 7) |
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
| Market functionality | All criteria | Not yet (Phases 4 and 5) |
| Worker functionality | All criteria | Not yet (Phase 2) |
| Persistence | All criteria | Not yet (Phase 2) |

Section 30 also requires that live verification needing unavailable credentials is reported as incomplete, never as passed.
