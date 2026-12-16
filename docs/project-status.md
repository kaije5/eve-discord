# Project status

Last updated: 2026-12-18 (P01 web design pass on `feat/web-design-system`; P02 grants and sync runner done on `feat/p02-grants`, awaiting owner review; P01 awaiting owner review). Update this file whenever a phase task finishes or a blocker appears. Do not mark unexecuted tests as passing.

Private release testing uses the [tag workflow](operations/release.md#private-candidates-and-container-publication). Candidate publication does not complete the live release checks.

## Release validation (2026-12-18)

Validated main `9d845a7` with Rust and Cargo 1.99.1. Earlier phase notes describe the checks available at the time.

- **Image and smoke passed** with Podman 5.4.2 and Docker Compose 2.26.1-4. `env -u SMOKE_ENV_FILE bash scripts/compose-smoke.sh` built the full image and exited 0 with 14 passes, including Redis persistence, expected Discord login rejection and a disposable backup restore (14 migrations applied, none pending). `podman run --rm --network none --entrypoint sh docker.io/library/eve-companion:local -c 'test -s /app/web/index.html && ls /app/web/assets | head'` confirmed the HTML, JS and CSS. **Not run** with dummy credentials were HTTP probes for `/healthz`, `/readyz`, `/metrics` and graceful shutdown after login.
- **Migrations passed** with SQLx 0.9.1 and SQLite 3.54.1. From an empty temporary directory, `cargo run --offline -j 2 --manifest-path "$S/migcheck/Cargo.toml"` ran a scratch harness ($S is the scratch directory). It used platform-storage's `Database::migrate_to(10)`, seeded two users and three characters, closed the database and copied it. On both the copy and an empty database, `Database::migrate()` twice left 14 successful migrations, `PRAGMA integrity_check` returned `ok` and `PRAGMA foreign_key_check` returned no rows. Joining by workspace preserved all three owner/character pairs. No HACKTOP database was accessed.
- **Workflow lint passed** with `"$S/actionlint/actionlint" -no-color .github/workflows/*.yml` (1.7.12). Adding `-shellcheck "$S/shellcheck/shellcheck-v0.12.0/shellcheck"` **failed** with SC2016 alone. The publish step intentionally quotes literal Markdown backticks in the printf format.
- **GitHub CI passed** on [main c46e23c](https://github.com/kaije5/eve-discord/actions/runs/50192334872) with the same workflow. The web job ran frozen pnpm install, typecheck, 24 Vitest tests, build and 14 Chromium tests. The test job used the health-checked `redis:7.4` service on loopback port 6379. All nine validation jobs passed. Tag publication was skipped.
- **Local checks passed** with `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `REDIS_URL=redis://127.0.0.1:40163 cargo test --workspace --all-features` (875 passed, 7 ignored, disposable Redis 7.4.12), `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`.

## P02 grants and synchronization · done on the branch, awaiting owner review (2026-12-18)

[Design](superpowers/specs/2026-12-18-p02-grants-design.md) · [Plan](superpowers/plans/2026-12-18-p02-grants.md) · [ADR 0029](adr/0029-credential-retention-and-grants-module.md) · [Web API](integrations/web-api.md) · [Secrets management](security/secrets-management.md#key-rotation)

What exists: `modules/grants` is the only holder of EVE credentials. A player grants one feature's scopes per character from the web panel; the refresh token is sealed with AES-256-GCM (grant, workspace and character bound as associated data) and the access token lives in memory only. A generic, generation-fenced sync runner runs registered sources. Disconnect, character removal and account deletion delete the credential, ask EVE to revoke it and purge each source's data. Grants are off by default (`EVE_COMPANION__GRANTS__ENABLED`) and need web sign-in. The production feature registry is empty until P03, so no ESI data is fetched and the panel offers nothing yet.

P02 test evidence, 2026-12-18 (rustc 1.99.1, Node 24.24.0, pnpm 10.34.6, Chromium from the local Playwright 1.66 cache, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features --no-fail-fast`: 855 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings` and `bash scripts/check-docs.sh` pass. `cargo build --workspace --release --locked` passes.
- `apps/web`: `pnpm install --frozen-lockfile`, `pnpm typecheck`, `pnpm test` (41 passed) and `pnpm e2e` (20 passed, desktop and mobile) pass.
- Acceptance, with the test that proves each:
  - Consent stores only the registered feature's scopes, the state is single-use and the refresh token is not in the database files in clear: `apps/companion/tests/grants_e2e.rs`.
  - Sync, refresh rotation (each refresh sends the previous result), a Redis flush that leaves the grant and ciphertext intact, disconnect with revoke and purge, a replayed old job that reaches neither EVE nor the source, and account deletion: the same test, over real SQLite and Redis.
  - An owner change between consent start and callback is refused, the browser of another workspace is refused with the state burned, a refresh that finishes after a disconnect is dropped, a cancelled consent burns its state, and a token near expiry is refreshed once: `modules/grants` (`consent`, `tokens`, `lifecycle`) and `modules/accounts` (`grants_tests`, `grants_web_tests`) tests.
  - Key rotation re-seals rows in batches without touching status or generation, skips rows changed meanwhile, and start-up fails on an unknown key id: `modules/grants/src/rotation.rs` tests.
  - Grants off registers no routes, metrics or callback routing, and grants on exposes the API behind a session and the metrics: `apps/companion/tests/runtime.rs`. Metrics carry no character, workspace, grant or key label: `apps/companion/src/metrics.rs` test.
  - The panel lists grants, scopes and per-source state, confirms before disconnecting, hides Connect without offers, and ignores a grants answer that arrives after sign-out: `apps/web` Vitest and Playwright tests.
- Deviation from the plan: the end-to-end test uses a scripted `TokenSource` instead of Wiremock SSO. The SSO wire format with signed tokens is covered in `crates/platform-eve/tests/sso_grant.rs`.
- Open live checks, owner action needed: a real EVE SSO consent with a registered scope; whether live SSO returns and rotates `refresh_token` and how its revoke endpoint answers; key rotation against the HACKTOP database (back it up first); that the EVE application registration lists the scopes future features will ask for; migrations `0012`, `0013` and `0014` (pending purges, pending removals and the purge counter) on HACKTOP.
- Not started: any feature module that registers a source (P03).

## Personal-first expansion · P01 in progress (2026-12-17)

[Personal-first roadmap](product/expansion-roadmap.md) · [P01–P10 delivery plan](superpowers/plans/2026-12-17-personal-first.md) · [Personal module specs](superpowers/specs/2026-12-17-personal-modules.md) · [Corporation scenarios](product/corporation-roadmap.md) · [Shared services decision](adr/0027-companion-web-and-discord.md) · [Corporation backlog](superpowers/plans/2026-12-16-wormhole-operations.md) · [Wanderer integration](integrations/wanderer.md) · [Platform design](superpowers/specs/2026-12-16-platform-expansion-design.md) · [P01 web plan](superpowers/plans/2026-12-16-w01-web-foundation.md) · [Web-first workspaces](adr/0028-web-first-workspaces-and-eve-sign-in.md) · [Web API](integrations/web-api.md)

Owner decisions 2026-12-17 ([ADR 0028](adr/0028-web-first-workspaces-and-eve-sign-in.md)): the web is the main surface, browser sign-in is EVE SSO only (no Discord OAuth), a workspace with its own ID owns private data, Discord is an optional attachment, sessions are Redis-backed with a 12-hour absolute lifetime, and the frontend uses pnpm. P01–P05 deliver one personal round trip; P06–P10 and C01–C06 follow. Hosted `wanderer.ltd` access awaits map administrator approval for C03 only. Existing Phase 9 monitoring and MVP release gates are unchanged.

### P01 progress
| Slice | State |
|---|---|
| 1 Workspace boundary | Done on `feat/personal-workspace-foundation-1`: `kernel::WorkspaceId`, migration `0011` (workspaces, characters by workspace, Discord as unique attachment, `owner_hash` column, backfill), `AccountsService::discord_actor` and `workspace_view` (foreign workspace answered as `NotFound`), account deletion removes the workspace. No Discord behavior changed. |
| 2 EVE web sign-in and sessions | Done on the branch, service and stores only (no HTTP route, cookie or CSRF yet, so no browser can sign in): token `owner` claim, `web_sign_in` rules (new, existing, sold character, unconfirmed link), `begin_web_login` / `complete_web_login`, session service over `kernel::SessionStore` with a Redis store, return-target validation, session revocation on account deletion, Discord `/eve-login` attaching to a web workspace. See [authentication](security/authentication.md#browser-sign-in-and-sessions-p01-adr-0028). |
| 3 HTTP | Done on the branch (pending owner review): `WEB__ENABLED` and `WEB__SESSION_TTL_SECS`, sign-in start, shared callback dispatch between `login:` and `weblogin:` states, login and session cookies, `GET /api/v1/me`, `POST /api/v1/session/logout` with Origin and CSRF checks, `no-store` headers, JSON 404 for unknown `/api` paths. See [web API](integrations/web-api.md). |
| 4 Web shell | Done on the branch (pending owner review): `apps/web` (Vite, React, TypeScript, pnpm 10.34.6, committed lockfile), states signed-out, signed-in, ended session, unavailable and not-found; Axum serves the built files from memory under `/app/` with a CSP; `Dockerfile` Node build stage (runtime image has no Node); CI `web` job. See [web API](integrations/web-api.md#web-shell-under-app). |
| 5 `/eve-dashboard` | Done on the branch (pending owner review): private command that replies with the plain `<public origin>/app/` address; registered only when web is enabled; every other command is unchanged. See [Discord integration](integrations/discord.md). |
| 6 Dashboard and acceptance | Done on the branch (pending owner review): `GET /api/v1/dashboard` (consent, delivery health, active alert count; no Discord id) and the dashboard panel in the shell; acceptance tests below. Market alerts and `UserDataEraser` stay keyed by Discord user ID (see the update in [ADR 0028](adr/0028-web-first-workspaces-and-eve-sign-in.md)). |

P01 web design pass, 2026-12-18 (branch `feat/web-design-system`; frontend only, no Rust or backend change; Node 24.24.0, pnpm 10.34.6, Chromium from the local Playwright 1.66 cache):
- Done: `apps/web` follows [DESIGN.md](../DESIGN.md): tokens as CSS custom properties (`src/styles/tokens.css`), self-hosted Overpass (Latin-subset variable WOFF2, OFL licence and provenance in `src/fonts/`), 240px navigation rail from 1024px and top bar with a menu sheet below, flat panels with hairlines, 44px controls, 3px Signal Blue focus ring. Shared components extracted: `Shell`, `Button`/`ButtonLink`, `StatusChip`, `Notice`, `DataTable`, `StatusList`. The character list is now a table; Discord details carry a round marker plus the unchanged sentence. No screen, route or API call was added; the line diagram component is not built because no P01 screen needs it. Favicon closed: `public/favicon.svg`, `favicon.ico` (16/32/48), `apple-touch-icon.png`, linked from `index.html`, served by the existing asset loader (no Rust change needed: types and CSP `img-src 'self'` already cover them).
- Seen failing first: 6 unit tests (character table, navigation, menu sheet, favicon links and font files; compile or assertion failure on missing features). One Playwright keyboard-order test failed once on a wrong Tab count in the test itself; fixed in the test.
- Clean `rm -rf node_modules dist` then `pnpm install --frozen-lockfile`, `pnpm typecheck`, `pnpm test` (31 passed), `pnpm build`, `pnpm e2e` (38 passed, 2 skipped by design: the navigation-sheet scan runs at 375 only and the rail-width check at 1280 only): all pass. New dev dependency `@axe-core/playwright` 4.14.1 (MPL-2.0, pulls `axe-core` 4.14.1; test-only, nothing ships in the bundle). Bundle: JS 227.8 kB (71.1 kB gzip), CSS 6.2 kB, font 31.2 kB.
- Automated accessibility (`e2e/a11y.spec.ts`): axe-core with tags wcag2a, wcag2aa, wcag21a, wcag21aa, wcag22aa on signed-out, ended-session notice, signed-in (Discord needing attention), signed-in without Discord, unavailable, not found, and the open menu sheet at 375: 0 violations at 1280 and 375. A one-off run showed 23 rules passed, the contrast rule evaluated 17 text nodes and nothing was left "incomplete". Playwright also checks: tab order (skip link, then navigation, then page; closed sheet is not tabbable; Escape closes the sheet and returns focus to Menu), the skip link, a computed 3px solid Signal Blue outline with 2px offset, no horizontal scroll at both widths, the rail is 240px wide at 1280, Overpass loaded from the app, favicon links return 200, no external requests.
- Checked by eye on screenshots only (Chromium, signed-in and signed-out at 1280, signed-in with the sheet open at 375): layout, hierarchy, long character name wrapping. Not checked: a screen reader (NVDA, VoiceOver, Orca), Firefox or Safari, a real phone, 200% text zoom and 320px width by hand (the 320px rule is only covered through 375), forced-colours mode, reduced motion (the CSS exists, no test), a real EVE SSO session. Axe covers only the automatable part of WCAG; focus order and announcements of `role="status"` and `role="alert"` messages are asserted in the DOM, not heard.
- After merging `main` (which added the P02 EVE permissions panel, `src/Grants.tsx`): the panel was moved onto the shared `Button`, `Notice` and `StatusChip` (new `caution`, `problem`, `good` tones) and the design tokens; its logic and texts are unchanged. Re-run on the merged tree after a clean install: typecheck pass, `pnpm test` 49 passed, `pnpm build` pass, `pnpm e2e` 48 passed, 2 skipped by design. Two axe scans were added for the panel (grant with reconnect chip and open disconnect confirmation; empty state), 0 violations at 1280 and 375. The panel was not checked by eye on a screenshot.
- Review fixes (Greptile on PR #15): `Button` and `ButtonLink` now merge a caller's `className` with the shared classes (unit test seen failing first); axe scans added for the successful sign-out, failed sign-out and unavailable Discord details notices. Final counts on this tree: `pnpm test` 50 passed, `pnpm e2e` 54 passed, 2 skipped by design; typecheck and build pass; 0 axe violations at 1280 and 375.
- Not run: the Rust checks from `AGENTS.md` (no Rust file changed), the image build and the CI `web` job on GitHub.
- Open, owner decision: the icon is a placeholder like `assets/icon.svg` (PRODUCT.md); the line diagram, `features/` folders and per-state loading skeletons wait for the first view that needs them.

P01 slice 6 test evidence and acceptance, 2026-12-17 (rustc 1.99.1, Node 24.24.0, pnpm 10.34.6, Chromium from the local Playwright 1.66 cache, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 705 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: pass. In `apps/web` (`pnpm install --frozen-lockfile`): typecheck and build pass, `pnpm test` 23 passed, `pnpm e2e` 14 passed (1280 px and 375 px).
- Seen failing first: 4 service tests and 5 HTTP tests for the dashboard (compile error on the missing `dashboard`), and 7 web unit tests (missing `fetchDashboard` and panel). Written after the code and passing at once, because they check behavior built in slice 2: `deleting_the_account_ends_its_browser_sessions` and `losing_every_session_forces_a_new_sign_in_but_loses_no_data` (the second is also the sign-in after a Redis reset: same workspace id and characters). Not mutation-checked in this slice. Two Playwright tests first failed on a test locator that also matched the new list items; the test was narrowed, not the shell.
- P01 acceptance, with the test that proves each:
  - Second account cannot read the first: `one_account_never_sees_the_dashboard_data_of_another`, `me_shows_only_the_signed_in_workspace`, `another_actors_workspace_is_indistinguishable_from_a_missing_one`, `dashboard_of_another_workspace_is_not_found_like_a_missing_one`.
  - Linked and unlinked views: `dashboard_of_a_web_only_workspace_has_no_discord_data`, `dashboard_shows_consent_delivery_and_alerts_without_the_discord_id`, web unit tests for connected, not connected, notifications off or blocked, unknown alert count.
  - Forwarded link isolation: `/eve-dashboard` replies with a plain address (slice 5); a browser without the session cookie gets `401` (`dashboard_needs_a_session_and_is_never_cached`); sign-in is bound to the browser that started it.
  - Expired session, logout, store outage: `an_expired_session_is_refused_and_its_cookie_cleared`, the logout matrix, `dashboard_during_a_session_store_outage_is_unavailable`.
  - Disabled web: `the_web_api_exists_only_when_web_is_enabled_and_never_disturbs_the_operational_routes`, `the_dashboard_command_exists_only_when_web_is_enabled`. Roll back by setting `EVE_COMPANION__WEB__ENABLED=false`; sessions then stop being served and no account data is touched.
  - Deleted account: `deleting_the_account_ends_its_browser_sessions` and the slice 2 service tests.
  - Discord-only functionality preserved: every existing command test and the Discord end-to-end tests pass unchanged; the six commands stay registered with web on or off.
- Not done in P01: same-user preference edits (no preference exists yet; P01 has no write from the web besides sign-out), and rekeying market alerts to workspaces (not needed while the web cannot create alerts).
- Not run, owner action needed: a real EVE SSO sign-in in a real browser (that live tokens carry `owner` and that it changes on transfer is unverified), the Discord commands in a real client, migration `0011` against the HACKTOP database (back up first). Members linked before P01 must run `/eve-login` once before signing in on the web.
- Open: sign-in starts have a global rate limit, not a per-address one; no favicon and no contrast tool run at the time of slice 6 (both closed by the design pass below); no screen reader was run; the alert count reuses a Discord-keyed port.
- Next: owner review of P01, then P02. Nothing past P01 has been started.

P01 slice 5 test evidence, 2026-12-17 (rustc 1.99.1, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 693 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: pass. `apps/web` was not touched in this slice, so its checks from slice 4 were not repeated.
- Seen failing first: the three `accounts` unit tests (compile error on the missing `DashboardLink`). Written after the code and passing at once, then mutation-checked: `discord_commands` (2 tests; making `command_set` always include the command failed both) and `discord_is_offered_the_dashboard_link_only_when_web_is_enabled` (offering the link with web off failed it); all restored.
- Not run: the command in a real Discord client. Registration, the ephemeral reply and the interaction contexts of `/eve-dashboard` rest on the same helpers as the other commands but are unverified live.
- Open: the reply does not check whether the caller has a linked character; it always gives the same text.

P01 slice 4 test evidence, 2026-12-17 (rustc 1.99.1, Node 24.24.0, pnpm 10.34.6, Chromium from the local Playwright 1.66 cache, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 687 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: pass.
- In `apps/web`, after deleting `node_modules` and `dist`: `pnpm install --frozen-lockfile`, `pnpm typecheck` and `pnpm build` pass; `pnpm test`: 17 passed (2 files); `pnpm e2e`: 14 passed (7 browser tests at 1280 px and 375 px). The Node stage of the `Dockerfile` was built alone with podman (`podman build --target web`) and produced the same hashed files as the local build.
- Seen failing first: the web unit tests (imports of the missing `./api` and `./App`); the two configuration documentation tests for the new key; the runtime tests for `/app/` (404 where the shell was expected) and for start-up without a shell (start-up succeeded). The 11 `web_assets` tests and the config tests for `ASSETS_DIR` and the `/app` callback path were written before the code but the code was added before they were first run, so a failing run was not recorded for them; two mutations of the code (serving the shell for missing files; dropping `nosniff`) each made tests fail and were restored. The Playwright tests were written against the finished shell; two failed at first (focus order assumption, expected 401 console line) and the tests were corrected, not the shell.
- Not run: the full container image build and `scripts/compose-smoke.sh` (several minutes, not run in this slice), the CI `web` job on GitHub, and any browser run against the real companion binary with a real EVE sign-in. The browser tests answer the API themselves; the real routes and the asset serving are covered by the Rust tests.
- Open: the shell has no dashboard content yet (slices 5 and 6). No icon or favicon. The shell is checked for focus order, skip link, widths 375 and 1280 and no horizontal scroll, but no screen reader or contrast tool was run.

P01 slice 3 test evidence, 2026-12-17 (rustc 1.99.1, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 673 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: pass.
- Written test-first or with the code in the same step: 21 HTTP tests in `modules/accounts/src/http/web_tests.rs` (cookie flags, hostile return targets, missing or foreign login cookie, cancelled sign-in, Discord login unaffected by a stale login cookie, `/me` isolation and expiry, store down gives 503, logout Origin and CSRF matrix, GET logout 405, JSON 404, rate limit, plain-http cookies), 5 service tests (dispatch, missing binding, cancel burns a web state, CSRF, rate limit), 5 configuration tests.
- Mutation-checked: an Origin check that always passes failed 2 tests; a CSRF check that always passes failed 1; a callback that ignores the login cookie failed many. All restored.
- Written after the code and passing at once (not seen failing): `the_web_api_exists_only_when_web_is_enabled_and_never_disturbs_the_operational_routes` (runtime wiring).
- Open: no real browser or live EVE SSO run; the web shell (slice 4) does not exist, so only `curl` or an address bar reaches the routes. Sign-in starts have a global, not a per-address, limit. Market alerts and `kernel::UserDataEraser` are still keyed by Discord user id.

P01 slice 2 test evidence, 2026-12-17 (rustc 1.99.1, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 641 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings` and `bash scripts/check-docs.sh`: pass. `cargo build --workspace --release --locked`: pass.
- Written test-first (compile failure on the missing API, then green): owner claim in the identity token (returned, absent, malformed); store rules for owner storage and refresh, new-character web workspace, unconfirmed link, missing owner claim, sold character (seller keeps workspace, Discord and consent; alt becomes primary), Discord attaching to a web workspace, refusal to merge, unchanged conflict between two Discord users, Discord takeover of a sold character; service tests for bound state, binding mismatch burning the state without reaching EVE, replay, unknown and oversized state, return-target allow-list (11 cases), legacy link needing Discord confirmation, absolute session lifetime (also when the store ignores TTL), a failing session store, bad tokens, sign-out keeping the character, account deletion revoking sessions, a session of a deleted workspace; Redis session store (set-if-absent, TTL on session and index, revoke, per-workspace revoke with count, loss of data).
- Written after the code (seen to pass at once, mutation-checked where noted): `concurrent_first_sign_ins_of_one_character_create_one_workspace`; `web_sign_in_end_to_end_records_the_owner_claim_from_the_token` (real SSO client against a mock EVE, real SQLite). Replacing the adapter's owner mapping with `None` made the end-to-end test fail, then it was restored.
- Changed for the new signatures, behavior unchanged: `link_character` takes the verified claim; `AccountsService::new` takes a session store; `AccountsConfig` has `session_ttl`.
- Open: no HTTP route, cookie or CSRF exists, so nothing here is reachable from a browser; the shared callback path still treats every state as a Discord login. Not verified against real EVE SSO: that live tokens carry `owner` and that it changes on a character transfer. Both need the owner's EVE application and a transferred or second-account character. No live Discord checks were run. A member whose character was linked before this change must run `/eve-login` once before signing in on the web.

P01 slice 1 test evidence, 2026-12-17 (rustc 1.99.1, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo test --workspace --all-features`: 607 passed, 0 failed, 7 ignored (opt-in live and load tests). `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings` and `bash scripts/check-docs.sh`: pass. `cargo build --workspace --release --locked`: pass.
- Seen failing first, for the missing API: `workspace_id_accepts_32_lowercase_hex`, `workspace_id_rejects_other_shapes` (kernel); `migration_0011_gives_each_existing_user_one_workspace_with_their_characters` (database at 0010 with two users, consent, blocked delivery and an alt, migrated to latest); `another_actors_workspace_is_indistinguishable_from_a_missing_one`, `discord_actor_is_created_once_and_reused`, `deleted_account_workspace_is_gone_and_a_new_one_is_not_the_old_one` (service).
- Written after the code and passed at once (not seen failing): `concurrent_first_uses_create_one_workspace` (eight concurrent first uses, one workspace) and `delete_user_removes_the_workspace_and_leaves_others`.
- Adjusted for the new schema, behavior unchanged: `operations_e2e` counts characters through the user's workspace; `dbtool` compares the applied count with `Database::known_migrations()` instead of the literal 10.
- Open: market alerts and `kernel::UserDataEraser` are still keyed by Discord user ID; they move to workspaces in a later P01 slice. A workspace without Discord cannot exist yet (slice 2 creates them). The migration was not run against the HACKTOP database; take a backup first (`docs/operations/backup-restore.md`).

## Phases
| Phase | State |
|---|---|
| 0 Research and validation | Done except the live items below |
| 1 Specifications and foundation | Merged in PR #1. Plan: `superpowers/plans/2026-12-14-phase-1-foundation.md`. Deferred minors resolved in Phase 8 (see `Known defects`) |
| 2 Persistence and workers | Merged in PR #2. Plan: `superpowers/plans/2026-12-15-phase-2-persistence-and-workers.md` |
| 3 Discord and EVE auth | Merged in PR #3. Login and profile passed. Further checks remain (see `Phase 3 not verified`). Plan: `superpowers/plans/2026-12-15-phase-3-discord-and-eve-auth.md` |
| 4 Market intelligence | Merged in PR #4. Plan: `superpowers/plans/2026-12-15-phase-4-market-intelligence.md` |
| 5 Alert engine | Merged in PR #5. Live alert commands still need verification (see `Phase 5 not verified`). Plan: `superpowers/plans/2026-12-15-phase-5-alert-engine.md` |
| 6 Notifications | Merged in PRs #6 and #7. [Plan](superpowers/plans/2026-12-15-phase-6-notifications.md). Test DM passed. Market alert delivery remains open. |
| 7 Operational readiness | [Merged in PR #8](superpowers/plans/2026-12-15-phase-7-operational-readiness.md): `/readyz`, full `/metrics` inventory, job lifecycle logs, Redis recovery from durable records, ten-minute retention, Compose deployment, verified backup and restore, end-to-end failure scenarios, one load measurement at the target size ([results](development/testing.md#capacity-and-recovery-measurements)). Not done: real-credential compose smoke and restore drill, production-sized measurements. Account deletion moved to Phase 8. |
| 8 Final review and release | [Merged in PR #9](superpowers/plans/2026-12-16-phase-8-final-review.md): `/eve-delete-account` ([ADR 0025](adr/0025-account-deletion-across-modules.md)), Phase 1 deferred defects fixed, [release review](development/release-review.md) with one Important finding fixed, [release checklist](operations/release.md). Release `0.1.0` is **not tagged** pending the remaining live checks. |
| 9 Operational monitoring backend | In progress, post-MVP. [Specification](superpowers/specs/2026-12-16-phase-9-monitoring.md) and [implementation jobs](superpowers/plans/2026-12-16-phase-9-monitoring.md). Jobs 9.1 (kernel evidence types and assessment rules, ADR 0026 accepted), 9.2 (collection and evaluation evidence providers, migration 0015) and 9.3 (delivery and platform evidence, gateway health, migration 0016) done. Jobs 9.4 to 9.6 not started: `Monitoring::sample` exists but nothing calls it, and there is no sampling, history or API. Frontend design deferred. |

## Phase 3 not verified
The owner confirmed login, profile and test DM on HACKTOP. See the [candidate results](operations/release.md#2-live-checks). The following checks remain open.
- EVE: refresh token present and discarded; real `iss`, `aud`, `exp` and token lifetime; JWKS `alg` (HS256 metadata conflict); `http://localhost` redirect; revoke format.
- Discord: registration of all twelve global commands; user-install in a DM and in a guild without the bot; test DM with "DMs from apps" off; uninstall gives `50278`; block gives `50007`; reinstall then test clears needs attention; another user's button press denied; `/eve-logout` removes the link.
Verified live: the real EVE metadata document parses and yields an authorization URL with PKCE S256 and no scope (`LIVE_EVE=1 cargo test -p platform-eve --test live_sso -- --ignored`, passed 2026-12-15). Opt-in live tests: `crates/platform-eve/tests/live_sso.rs`, `modules/accounts/tests/live_discord.rs` (`LIVE_DISCORD=1`, not run).

## Decisions
See [design section 6](superpowers/specs/2026-12-14-eve-companion-mvp-design.md) and its section 10, and the decisions list in [technical validation](research/technical-validation.md).

## Test results
Phase 9 job 9.3, 2026-12-17 (Redis 7.4 in an isolated local podman container, `REDIS_URL` set): 33 new tests, each seen failing first (the kernel outcome warnings, the delivery monitor, `due::oldest_due`, `EsiStats::last_success`, `GatewayHealth` and `PlatformMonitor` against stubs or neutered code): kernel 6, `market_alerts::delivery_monitor` 11, `platform-storage` due work 5, ESI last success 1, gateway health 3, companion monitoring 7 (platform checks, a hung probe, due work, a failed or hung stage provider leaving only its slot empty, and the three real stage providers agreeing that an empty system is `idle`). `cargo test --workspace --all-features`: 673 passed, 0 failed, 7 ignored. Strict workspace Clippy, `cargo fmt --check` and `bash scripts/check-docs.sh` pass. The `dbtool` test now counts shipped migrations instead of hard-coding the number, after migrations 0011 and 0012 each broke it. Process notes: the outcome-warning logic, the delivery monitor and the first cut of the stuck-claim boundary were written before their tests; I neutered or reverted that code, watched the tests fail, then restored it. Not verified: the gateway event hook (`FullEvent::ShardStageUpdate` to `GatewayHealth`) has no automated test because it needs a live Discord connection (the state machine behind it is tested); nothing was run against Discord or Redis loss in a live process (Redis loss is a probe returning `false`); `cargo build --release --locked` and `cargo audit` not run. Redis stream backlog is not read (see [observability](operations/observability.md#delivery-and-platform-job-93)).

Phase 9 job 9.2, 2026-12-16 (Redis 7.4 in an isolated local podman container, `REDIS_URL` set): 23 new tests, each seen failing first (`todo!()` stubs, a zero baseline revision, missing columns): 9 in `market_data::monitor` (demand listing, holder counts, no demand, shared market counted once, missing, stale, conditional refresh, one stalled market among healthy ones, stored baseline revision) and 14 in `market_alerts::monitor` (idle, current and duplicate evaluation, new snapshot, stalled alert not hidden by newer snapshots, one stalled alert among healthy ones, baseline-only change, no baseline, no matching order, missing and stale snapshots, lost demand hold, paused and deleted alerts, resume, legacy rows without proof, query plan). `cargo test --workspace --all-features`: 640 passed, 0 failed, 7 ignored (the first run found `dbtool` asserting ten applied migrations; updated to eleven, a consequence of the new migration). Strict workspace Clippy and `cargo fmt --check` pass. Not run: `cargo build --release --locked`, `bash scripts/check-docs.sh` after the final doc edit (run before commit, see commit), `cargo audit`. Unchanged ESI request counts hold by construction (the providers issue SQLite reads only, and no collector code changed); no request counter was measured. Not covered by tests: completed one-time alerts (the same `status = 'active'` filter as paused and deleted), a stalled evaluator across several unevaluated snapshots (see the age limitation in [observability](operations/observability.md#evidence-providers-phase-9-job-92)).

Phase 9 job 9.1, 2026-12-16 (Redis 7.4 in an isolated local podman container, `REDIS_URL` set): 18 new `kernel::monitoring` tests (15 example, 2 property, 1 serialization) each seen failing first on `todo!()`, then passing. `cargo test --workspace --all-features`: 617 passed, 0 failed, 7 ignored. `cargo fmt --all -- --check`, strict workspace Clippy and `bash scripts/check-docs.sh`: pass. `cargo build --workspace --release --locked` not run for this job (kernel-only addition, no dependency change). Not verified: no provider, sampler, storage or API exists yet (jobs 9.2 to 9.6).

Phase 8, 2026-12-16, revision `30e0b0e` (rustc 1.99.1, Redis 7.4 in an isolated local podman container, `REDIS_URL` set):
- `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: pass.
- `cargo test --workspace --all-features`: 597 passed, 0 failed, 7 ignored (opt-in live and load tests). After the final review fix: 599 passed, 0 failed, 7 ignored; fmt and clippy clean.
- `cargo audit`: no vulnerabilities, one accepted warning (`chrono` unmaintained). `cargo tree -d`: `reqwest` 0.12 (vendored serenity) and 0.13 (`platform-eve`) as before; no second TLS stack.
- `bash scripts/compose-smoke.sh` at revision `39db64b` (the last change to the image and the script; later commits change application code and docs only): 14 PASS, 2 BLOCKED (HTTP probes and graceful stop need a real Discord login), exit 0.
- New tests, each seen failing first except where noted: kernel eraser port; six market-alerts eraser tests (the delivery test passed before any change and stays as a regression test); five accounts deletion tests; command, button and render tests for `/eve-delete-account`; `account_deletion_removes_user_data_and_stops_collection` (written after the service existed; a mutation without the eraser made it fail); three `.env` tests; two signal tests; `production_requires_an_esi_user_agent_with_a_contact`.

### Phase 8 not verified
- `/eve-delete-account` has not run against Discord.
- See the [release checklist](operations/release.md#2-live-checks) for partial live results and outstanding checks.
- The fatal-error log line and the image changes have no automated failing-first test. They were checked by a manual run (JSON `ERROR` record, exit 1) and by the Compose smoke test.

Phase 6, 2026-12-15 (Redis 7.4, isolated local container)
- Locked workspace tests with all features passed (519 passed, 0 failed, 6 opt-in live tests ignored). Formatting, strict workspace Clippy, locked release build and documentation checks passed.
- The end-to-end test uses mocked ESI and a recording Discord sink with SQLite, Redis, the scheduler, dispatcher and supervisor. Two alerts share collection and deliver distinct messages once. A second user cannot pause the alert, and the owner's pause releases demand.
- Regression tests cover atomic rollback, Phase 5 backfill, concurrent and stale jobs, consent changes, account repair, timeouts, retry deadlines and correlation, nonce enforcement, completed alerts and expired buttons.

### Phase 6 not verified
The owner confirmed the test DM. Market alert DM delivery, interactive buttons, block and uninstall responses and recovery are still unverified. See the [live checklist](development/testing.md#phase-6-notification-checks) and [delivery failure windows](architecture/notification-delivery.md#failure-windows). Guild delivery remains deferred by the approved design.

Phase 6 task 1, 2026-12-15 (Redis 7.4):
- Three new formatter tests failed first on the missing function, then passed. Workspace tests with all features and the lockfile passed (503 passed, 6 live tests ignored). Formatting, strict workspace Clippy, locked release build and documentation checks passed. No live Discord messages were sent.

Phase 1, clean clone of the branch, 2026-12-15 (rustc 1.99.1):
- `cargo fmt --all -- --check`: pass. `cargo clippy --workspace --all-targets --all-features -- -D warnings`: pass.
- `cargo test --workspace --all-features`: 36 passed, 0 failed (config 22, config_env 1, http 8, logging 5).
- `cargo build --workspace --release --locked`: pass. `bash scripts/check-docs.sh`: pass.
- Container: image builds with podman (about 81 MB); runs as UID 10001; `/healthz` returns `ok`; SIGTERM stops it with exit 0 in under 1 s.
- Phase 1 review fixes: `config_env` test (non-UTF-8 environment values no longer panic or print the value) and `APP__ENVIRONMENT` now required; both written failing first.
- Binary smoke test: `/healthz` ok; SIGTERM exits 0; missing configuration and an occupied port each exit 1 with a message naming the problem and no secret.

Phase 2, 2026-12-15 (rustc 1.99.1, Redis 7.4 in a local podman container, `REDIS_URL` set):
- `cargo fmt --all -- --check`: pass. `cargo clippy --workspace --all-targets --all-features -- -D warnings`: pass.
- `cargo test --workspace --all-features`: 180 passed, 0 failed. By area: kernel 16; observability 5; platform-storage 32 (migrate 4, pool 3, outbox 11, executions 8, schedule 6); platform-jobs 87 (streams 12, retry 6, delayed 4, lease 6, supervisor 26, dispatcher 11, scheduler 13, acceptance 9); companion 40 (unit 1, config 26, config_env 1, http 8, runtime 4). The acceptance and supervisor suites were run repeatedly and stayed green.
- Whole-branch review fixes (each written failing first): a redelivery can no longer overwrite a `succeeded` execution row; storage transactions use `BEGIN IMMEDIATE`; the Redis epoch marker is set only after the outbox reset; Redis data loss while running recreates the stream groups and republishes unfinished rows without a restart; a job type at its concurrency limit no longer holds a global slot, so other types keep running; lease renewal runs beside the handler instead of inside its poll loop.
- Review minors fixed afterwards, each with a failing-first test where one is possible: unique outbox key; poison outbox and schedule rows skipped; orphaned `running` execution rows closed at start-up; scheduler no longer stops when queue depth is unreadable; handler panics contained and dead-lettered; one stable consumer name; `XAUTOCLAIM` cursor kept between passes; entries a process already holds are not reclaimed back to it; delivery counts fetched in one pipelined call; dead-letter and ack atomic; lease-release errors logged; `LEASE_TTL_SECS <= RECLAIM_IDLE_SECS` validated; a failing front service now stops its sibling.
- Greptile review of PR #2 (7 findings) fixed: a replayed attempt after a retry reopens its row and records success; a handler stops when its lease is lost; the dispatcher and scheduler leave full queues out of their queries so they cannot hide rows for queues with room; the in-memory wait list is bounded without pausing reads; job streams are no longer trimmed with `MAXLEN` (only the dead-letter stream is); the scheduler re-reads each schedule inside its write transaction; the dispatcher stops between batches on shutdown. Second review round: a poison schedule's disable is committed; the dead-letter copy and acknowledgement run in one script so a failed copy keeps the message; a timed-out or lease-lost handler is awaited before its retry; start-up only closes `running` rows older than the longest timeout plus lease, so a second instance's live attempts are left alone. Third round: redeliveries Redis counts while an entry only waits for a free job slot (skipped as already held, or let go past the wait-list cap) are subtracted from its delivery count, so a long backlog cannot trip the redelivery limit.
- `cargo build --workspace --release --locked`: pass. `bash scripts/check-docs.sh`: pass.
- `cargo tree -d --workspace`: duplicates are `syn` 2 and 3, `hashbrown` 0.16 and 0.17, and two `futures-*` crates. No duplicate TLS or HTTP stack (`reqwest` and `serenity` are not yet in the workspace).

### Phase 2 not verified
- The Redis-backed tests subsequently passed in GitHub CI (see Release validation).
- Nothing measures throughput, latency or database growth; the performance and retention estimates belong to Phase 7.
- Redis AOF persistence and a real Redis restart were not exercised. Connection loss was simulated by killing the client connection and by making `XADD` fail with `WRONGTYPE`.
- `testcontainers` against podman is still untried; tests use `REDIS_URL`.
- The dispatcher and scheduler assume a single running instance; there is no leader election.
- Fixes without a failing-first test: lease renewal no longer stalls the handler, atomic dead-letter, lease-release logging and the batched delivery counts (existing tests cover the behavior; a Redis fault or crash between two commands cannot be injected). Reproducing the renewal stall needs a stalled Redis, and pausing the shared test server would disturb parallel tests.
- Deliveries held back by a saturated job type wait in memory and stay pending. They are not handed back to the same process, but a second instance could reclaim them; the lease keeps that safe.
- A handler stopped for a lost lease may already have sent a side effect; modules must make their effects idempotent by the job's idempotency key. The job system gives no fencing token.
- Redelivery after a reclaim counts toward the redelivery limit even when the message only bounced off a held lease. Config validation (`LEASE_TTL_SECS` must not exceed `RECLAIM_IDLE_SECS`, which must exceed the execution timeout) makes that case rare; the count is not corrected.

### Phase 1 not verified
- GitHub CI and standalone actionlint subsequently passed (see Release validation for the optional ShellCheck finding).
- `cargo audit` has not been run locally or in CI.
- The `HEALTHCHECK` instruction is ignored by podman in OCI format; the check command itself was run by hand inside the container.

Phase 3, 2026-12-15 (rustc 1.99.1, Redis 7.4 in a local podman container, `REDIS_URL` set):
- `cargo fmt --all -- --check`: pass. `cargo clippy --workspace --all-targets --all-features -- -D warnings`: pass. `bash scripts/check-docs.sh`: pass. `cargo build --workspace --release --locked`: pass. The container image builds with podman (it copies `modules/`); it was not run against Discord.
- `cargo test --workspace --all-features`: 332 passed, 0 failed, plus 2 live tests ignored by design. Phase 3 areas: kernel 18; platform-jobs ephemeral 5 (Redis); platform-eve 43 (metadata 12, token 31); platform-discord 15; accounts 67 (unit 66, callback end-to-end 1); companion config 30, http 9, runtime 8.

Phase 4, 2026-12-15 (rustc 1.99.1, Redis 7.4 in a local podman container, `REDIS_URL` set):
- `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: clean.
- `cargo test --workspace --all-features`: 444 passed, 0 failed, plus 6 live tests ignored by design. Phase 4 areas: market-data 65 unit plus 1 end-to-end (mocked ESI, real SQLite and Redis, real scheduler, dispatcher and supervisor); companion config 33.
- `LIVE_ESI=1 cargo test -p platform-eve --test live_esi -- --ignored`: 4 passed against the finished client (ETag `304` costs one token, order `range` and `min_volume` values, history headers, SDE index).
- `cargo tree -d` shows two `reqwest` versions (0.12 from the vendored `serenity`, 0.13 from `platform-eve`) and other duplicates of small crates; none is a second TLS stack added in Phase 4.
- A fix outside Phase 4: the accounts test `migration_0003_applies_after_0002` asserted the whole migration history and broke when migrations 0004 and 0005 were added; it now checks the first three versions.

### Phase 4 not verified
- Order and baseline events (`MarketSnapshotUpdated`, `MarketBaselineUpdated`) are written to the outbox only when the collectors are built with `publish_events = true`. The composition root passes `false` until Phase 5 consumes `jobs:alerts:evaluate`; the end-to-end test covers the `true` path.
- The SDE download is tested against fixtures and the live index only; a full live import of the 6 tables into SQLite was not run in this phase.
- ESI behavior under sustained load (rate-budget recovery, many markets) is covered by unit tests with a manual clock, not measured live.
- The `/eve-*` market commands and alerts arrived in Phase 5; the composition root now publishes both market events.

Phase 5, 2026-12-15 (rustc 1.99.1, Redis 7.4 in a local podman container, `REDIS_URL` set):
- `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`: clean.
- `cargo test --workspace --all-features`: 499 passed, 0 failed, plus 6 live tests ignored by design. Phase 5 areas: market-alerts 41 (domain and property tests 10, errors 1, service and evaluator against real SQLite 21, Discord input, rendering and command list 9); market-data 72 unit plus 1 end-to-end (holders replace the demand counter); accounts 74 unit plus 1 end-to-end (notification policy, shared command limit); platform-discord 17 (shared `BotData`); companion `alerts_e2e` 1 (mocked ESI, real SQLite and Redis, real scheduler, dispatcher and supervisor: two alerts share one subscription, both fire once despite duplicate evaluations, another user is refused, pausing stops all ESI requests, reconcile after restart).
- `cargo tree -d`: no new crate; `market-alerts` uses existing workspace dependencies.
- Changes outside the new module: `MarketDemand` is now idempotent by holder ([ADR 0021](adr/0021-idempotent-market-demand-holders.md), migration 0006); `BotData` moved to `platform-discord` and two `kernel` ports were added ([ADR 0022](adr/0022-shared-discord-data-and-cross-module-ports.md)); `CatalogLookup` gained `region_name` and `station`; the composition root turns market events on.

### Phase 5 not verified
- The six alert commands have not run against Discord: registration, autocomplete, option choices, embed length with real data and the ephemeral replies are tested only through pure functions and the command list.
- Phase 6 now queues and delivers eligible events, including pending crossings from Phase 5.
- Hysteresis is implemented and stored per alert (default 0) but no command sets it.
- `/eve-delete-alert` deletes without a confirmation dialog (master prompt 8.8 lists confirmations as optional); deletion is a soft delete and keeps the event history.
- Station autocomplete is not narrowed to the chosen region (poise autocomplete cannot read other options); a mismatch is rejected on create. Player-structure ids are accepted without verification (no authenticated structure lookup in the MVP).
- If releasing a completed one-time alert's market fails after its commit, collection continues until the next start-up reconcile.
- Event retention and the deleted-alert cleanup belong to Phase 7.

## Phase 1 acceptance (master prompt section 28)
| Bullet | Delivered by | State |
|---|---|---|
| Create product documentation | Task 2 skeleton, product docs filled at acceptance | Done (short form; requirement detail grows per phase) |
| Create architecture documentation | Task 2 skeleton; `overview.md` filled; others planned for their phases | Partly: by design, each document is filled in the phase that owns it |
| Create ADRs | Task 4, 16 ADRs | Done |
| Create `AGENTS.md` | Task 3 | Done |
| Initialize Cargo workspace | Task 1 | Done |
| Establish code-quality standards | Task 1 lints, `AGENTS.md`, CI | Done |
| Configure CI | Task 8 | Passed on GitHub in run 50192334872 |
| Implement strongly typed configuration | Task 6 | Done |
| Establish startup and shutdown | Tasks 5 and 7 | Done |

## Blockers
None.

## Known defects
Phase 1 deferred minors, resolved in Phase 8:
- Malformed `.env` half-loaded, parent directories searched: fixed. Only `./.env` is read, as a whole or not at all, and a bad line is named by number.
- Fatal start-up errors only on stderr: fixed. They are also logged as a structured `error` record when logging is up.
- A second SIGTERM or Ctrl-C did not force an exit: fixed (exit 130).
- Shutdown timeout above Docker's stop timeout: fixed in Phase 7 (`stop_grace_period: 45s`).
- Image `HEALTHCHECK` hard-coded port 8080: fixed. It follows `EVE_COMPANION__APP__BIND_ADDR`.
- `/app` writable by the app user: fixed. The image gives it only `/app/data`.
- `APP__ENVIRONMENT` matching is case-sensitive: kept on purpose. It fails closed and names the key.

Open minors: `chrono` unmaintained via the vendored `serenity` (RUSTSEC-2026-0543, no fix available). See the [release review](development/release-review.md).

## Remaining validation (live)
- Discord: the "DMs from apps" privacy setting effect, not conclusively tested ([discord-platform](research/discord-platform.md)).
- EVE SSO: `localhost` redirect, refresh-token rotation and lifetime, access-token lifetime and issuer value, revoke format ([eve-sso](research/eve-sso.md)).
- ESI: `If-None-Match` 304 behavior and cost, `range` and `min_volume` semantics, shared IP bucket, SDE license and `published` field, items over one order page ([eve-esi](research/eve-esi.md)).
- Test infrastructure: `testcontainers` against podman on this host ([rust-dependencies](research/rust-dependencies.md)).

## External configuration required
- A Discord test application with a bot token (available to the owner).
- An EVE developer application with client ID, secret and a registered callback URL (available to the owner).
- A public HTTPS callback for EVE SSO through Tailscale Funnel. Configured on HACKTOP port 10000 and verified during login.
