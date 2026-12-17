# P01 · Web foundation implementation plan (formerly W01a)

**Approved 2026-12-17 with [ADR 0028](../../adr/0028-web-first-workspaces-and-eve-sign-in.md): web first, EVE SSO sign-in, workspace-owned data, Discord optional.** Read `AGENTS.md`, [status](../../project-status.md), [ADR 0027](../../adr/0027-companion-web-and-discord.md), [design](../specs/2026-12-16-platform-expansion-design.md), [authentication](../../security/authentication.md) and [dependency rules](../../architecture/dependency-graph.md). Do not mark the Phase 8 live checks complete based on this work.

## Owner decisions (2026-12-17)

1. Entry: the browser is the main surface. Sign-in with EVE SSO creates or opens a workspace; Discord is attached later and only for commands and DMs. No Discord OAuth.
2. Session: opaque random cookie, digest in Redis, 12-hour absolute lifetime, no sliding renewal, deny on store failure.
3. Workspace: own random ID; characters and Discord attach to it; existing users migrated one workspace per Discord user.
4. Frontend: Vite, React, TypeScript, pnpm pinned with a committed lockfile; no production Node process.

## Thin slice and limits

A player can sign in on the web with an EVE character, see their private workspace and sign out; a Discord user sees the same workspace. No market mutation, guild permissions, private EVE scopes or production deployment. Preserve bot-only startup and every existing command. Each slice: failing test first, record the expected failure, implement, refactor, update docs, record evidence.

1. **Workspace boundary.** Kernel `WorkspaceId`. Migration `0011` rebuilds the accounts tables around `accounts_workspaces`: characters keyed by workspace, Discord user as an optional unique attachment, nullable `owner_hash` per character, backfill one workspace per existing Discord user. Store and service resolve a Discord actor's workspace (created once, race-safe), give an owner-scoped workspace view and deny any other workspace with the same `NotFound` as a missing one. Account deletion removes the workspace. Existing Discord tests stay green.
2. **EVE web sign-in and sessions.** Parse and store the token `owner` claim at link time. Separate one-time state purpose for web sign-in on the existing callback. Sign-in rules from ADR 0028: new character → new workspace; owner mismatch → detach and start fresh; missing stored owner → refuse with "confirm in Discord". Session port with injected clock and fake store: creation, digest-only storage, expiry, revoke, store failure, replay of state, malicious return target. Discord `/eve-login` attaches Discord to a character's workspace or refuses a merge.
3. **HTTP.** `/api/v1/me`, `/api/v1/session/logout`, sign-in start and callback routes in accounts, composed in `apps/companion/src/{http,wiring}.rs`; `WEB__ENABLED` gate in `apps/companion/src/config/`. Test unauthenticated denial, cookie flags, origin and CSRF, `no-store`, actor isolation and API 404s before any static fallback. EVE callback, health checks and web-disabled startup still work.
4. **Web shell.** `apps/web/` with pinned pnpm, lockfile, typecheck, unit tests and production build. Signed-out, signed-in, expired and SSO-unavailable states at mobile and desktop widths; keyboard navigation; reload of direct paths. Axum serves built assets only. `Dockerfile` and CI build stage, no Node at runtime.
5. **Discord handoff.** Private `/eve-dashboard` replies with a plain URL. A forwarded link does not authenticate; old commands stay registered; web disabled removes the entry.
6. **Dashboard content and acceptance.** Characters, Discord connection, consent and delivery, alert summary for the signed-in workspace only. Market alerts rekeyed to workspace by migration if the dashboard needs it. Revoke sessions on account deletion; Redis reset forces sign-in without losing data; a second account cannot read the first. Live SSO and Discord checks need owner configuration and are reported separately. Roll back by disabling web and revoking sessions, not by deleting accounts.

## Verification and handover

Run `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features`, `cargo build --workspace --release --locked` and `bash scripts/check-docs.sh`. From slice 4 also `pnpm install --frozen-lockfile`, typecheck, unit, browser and build commands, recorded exactly. Update integration, deployment, security and testing docs and record evidence, open checks and the next task in project status. After P01, stop for owner review before P02.
