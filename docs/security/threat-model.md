# Threat model

Authoritative source for security assumptions, threats and mitigations.

Status: Phase 3 scope (accounts, SSO, Discord delivery). Market modules extend it in Phases 4 and 5.

## Assets
EVE client secret and Discord bot token (secrets); the link between a Discord account and an EVE character (personal data); consent and delivery state; the ability to send private messages as the bot.

## Trust boundaries
| Boundary | Trust |
|---|---|
| Discord gateway and REST | Authenticates users; interaction payloads are trusted for the user id only. |
| EVE SSO and JWKS | Authenticates characters; every token is validated, nothing in a response is trusted unchecked. |
| Public callback URL (Tailscale Funnel) | Untrusted internet. Only the callback path is published. |
| Redis | Trusted store for short-lived state; holds no credentials; rebuildable. |
| PostgreSQL | Source of truth. Holds no plaintext credentials; grant tokens are stored only encrypted, and the key is kept outside the database and its backups. Reachable only on an internal Compose network, with a password that exists once (`POSTGRES_PASSWORD`). Backups are private files (0700 directory, 0600 files) that still hold personal data. |

## Threats
| Threat | Mitigation | Proving test |
|---|---|---|
| Callback replay | State consumed with `GETDEL`; second use is `400` | `replayed_callback_second_time_is_400`, `state_is_single_use`, `concurrent_takes_yield_exactly_one_winner` |
| State guessing or fixation | At least 128 bits from the OS RNG; state bound to the Discord user; short TTL | `begin_login_stores_bound_state_with_ttl_and_returns_url`, `state_for_user_a_never_links_to_user_b`, `put_sets_a_ttl` |
| Missing, forged or oversized state | `400` before any call to EVE | `missing_state_is_400_and_never_calls_identity`, `unknown_state_is_400`, `unknown_state_never_calls_identity`, `state_longer_than_128_bytes_is_400_without_touching_the_store` |
| Login-CSRF (see below) | Identity-only login, success page names the Discord account, single-use state | `success_links_and_shows_name_escaped` |
| Forged or hostile JWT | RS256 pinned, `kid` lookup, issuer, audience, expiry and subject checks | `rejects_alg_none`, `rejects_hs256_signed_with_public_key_bytes`, `rejects_bad_signature`, `rejects_audience_without_client_id`, `rejects_audience_without_eve_online`, `rejects_unknown_issuer`, `rejects_expired`, `rejects_sub_wrong_shape`, `rejects_truncated_jwt` |
| JWKS flooding through unknown `kid` | At most one refetch per 30 s | `unknown_kid_hammering_does_not_refetch_every_time` |
| Hostile EVE responses | Redirects not followed; bodies read in bounded chunks (256 KiB); garbage and 5xx map to typed errors; pages show no upstream text | `token_redirects_are_not_followed`, `an_endless_chunked_body_stops_at_the_limit`, `metadata_that_streams_forever_is_cut_at_the_size_limit`, `garbage_body_is_upstream_protocol`, `token_endpoint_5xx_is_transient`, `identity_failures_map_to_status_and_hide_details` |
| Character takeover | A character belongs to at most one Discord user; no overwrite | `character_linked_to_another_user_conflicts`, `character_owned_by_another_user_is_refused_and_not_overwritten` |
| Component spoofing (button pressed by another user) | `authorize` on every press; private refusal; no state change | `authorize_rejects_other_user`, `authorize_rejects_malformed_unknown_and_oversized_ids`, `a_denied_press_reveals_nothing_about_the_owner` |
| Command and test-DM abuse | Per-user per-minute command limit; one test DM per user per 60 s, refused without contacting Discord | `commands_are_rate_limited_per_user`, `every_command_runs_the_shared_rate_check_before_its_body`, `second_test_within_60s_is_refused_without_calling_sink`, `concurrent_confirmations_send_only_one_message`, `concurrent_claims_admit_exactly_one`, `failed_test_still_counts_toward_the_cooldown` |
| Retrying permanent Discord failures | `50278` and `50007` are permanent, set needs attention, never retried | `code_50278_is_app_uninstalled`, `code_50007_is_blocked`, `app_uninstalled_sets_needs_attention_and_is_not_retried`, `blocked_sets_needs_attention` |
| Secret leakage | `secrecy` types; errors and `Debug` carry no code, token or secret; pages never echo input | `errors_and_debug_never_contain_secret_code_or_token`, `response_never_contains_code_state_or_secret`, `failure_text_never_carries_discord_message_or_url`, Phase 1 configuration tests |
| Callback flooding | Unknown state is rejected with one Redis call and no call to EVE; there is no per-IP limiter (residual risk, see below) | `unknown_state_is_400`, `unknown_state_never_calls_identity` |
| Page injection or framing | Escaped output, `default-src 'none'` CSP, `nosniff`, `no-store`, `no-referrer` | `security_headers_present_on_every_response`, `success_links_and_shows_name_escaped` |
| Deleting another user's data | `/eve-delete-account` acts only on the caller; confirmation buttons are owner-checked; erasers filter by the caller's id | `authorize_rejects_other_user`, `erase_user_removes_alerts_events_and_notifications_of_only_that_user`, `delete_user_removes_characters_and_user_row_only_for_that_user`, `account_deletion_removes_user_data_and_stops_collection` |
| Data surviving a deletion | Alerts marked deleted before rows go; erasers run before and after the account rows; a delivery for a removed crossing ends without sending; one in flight ends without error | `evaluation_started_before_erase_leaves_no_orphan_event`, `delivery_of_an_erased_event_ends_without_retry`, `erasing_during_a_send_ends_the_job_without_error`, `an_alert_erased_between_the_two_reads_of_load_ends_the_job`, `delete_account_runs_erasers_before_and_after_own_rows` |
| Integer overflow of ids | Discord and character ids are converted with checks | `discord_id_above_i64_max_is_rejected_before_sql`, `accepts_the_largest_signed_id` |

## Login-CSRF
Attack: an attacker runs `/eve-login`, then tricks a victim into opening that authorization URL and logging in. The victim's character is then linked to the attacker's Discord account.
Impact:
- The attacker gains no access to the victim's EVE data: the login carries no scope by default and no token is kept. Notifications for the attacker's account never reach the victim.
- The attack cannot take over the victim's Discord account, because the state binds the login to the attacker's own Discord user.
- **Squatting.** A character belongs to at most one Discord user and is never overwritten. While the attacker's link exists, the victim's own `/eve-login` fails with "already linked to another Discord account", and the victim cannot clear it, because only the owner of the link can run `/eve-logout`. This is a denial of service on one character, repeatable per victim.
Mitigations: the state is single use and expires; the success page names the Discord account being linked (by id, so a victim cannot easily tell it from their own: a weak signal); the login never grants privilege.
Recovery: an operator deletes the row in `accounts_characters` for that character id; the victim then logs in again. No automated recovery exists. Letting a fresh login move a character was considered and rejected for now: a CSRF would then silently unlink a legitimate owner, which is worse than squatting. Reconsider together with showing the Discord username on the page and binding the browser session to the login (for example a cookie set when the link is opened); that binding is required before any feature retains a token or scope.

## Residual risks
The callback has no per-client rate limit: a flood of bogus requests costs one Redis call each and never reaches EVE. Put a limit in front of the Funnel if that becomes a problem. Redis compromise lets an attacker read pending states for up to the TTL. The bot token grants the ability to send as the bot; rotate it through the Discord developer portal. Backups keep a deleted user's data until they expire ([data retention](data-retention.md#account-deletion)). Live behavior of EVE and Discord is not yet verified (see `docs/project-status.md`).
