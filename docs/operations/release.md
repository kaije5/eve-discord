# Release

> **Go migration ([ADR 0040](../adr/0040-go-backend-migration.md)).** This document describes the Rust backend (L02 reference). The Go replacement in `backend/` follows the same boundaries with checked package imports; its rules are added in G01. Both backends share the PostgreSQL schema.

Authoritative checklist for releasing EVE Companion. First release: `0.1.0` (the MVP). The owner decides when to tag. No tag, GitHub release or image push happens without that decision.

## 1. Automated gates
Run on the exact commit to be tagged, with a test Redis (`REDIS_URL`, see [testing](../development/testing.md)):

```sh
cargo fmt --all -- --check
cargo clippy --workspace --all-targets --all-features -- -D warnings
cargo test --workspace --all-features
cargo build --workspace --release --locked
bash scripts/check-docs.sh
cargo audit
cargo tree -d
bash scripts/compose-smoke.sh
```

All must pass. `cargo audit` may report only the warnings accepted in the [release review](../development/release-review.md). `cargo tree -d` must not show a second TLS stack. CI runs the same gates on the pull request.

## 2. Live checks
Each check must pass or be accepted in writing as a known limitation before tagging `0.1.0`.

### Passed on HACKTOP, 2026-12-16

[Private candidate v0.1.0-rc.1](https://github.com/kaije5/eve-discord/releases/tag/v0.1.0-rc.1) ran from the [published image](https://github.com/kaije5/eve-discord/actions/runs/49823013562) at commit `5f62303`.

- [x] The owner confirmed the Discord sequence `/eve-login`, `/eve-profile` and `/eve-test-notification`, including receipt of the test DM. Login used the HTTPS Funnel callback, PKCE S256 with a client secret and no requested EVE scopes.
- [x] The host pulled the pinned image and started the app with real Discord credentials. Podman reported both Redis and the app healthy after a host Compose override supplied the app health check.
- [x] Local `/healthz`, `/readyz` and `/metrics` returned HTTP 200. Funnel returned 400 for a callback without OAuth parameters and 404 for public `/healthz`.

### Remaining checks

- [ ] EVE SSO: the remaining Phase 3 checks in [project status](../project-status.md#phase-3-not-verified) (issuer and lifetimes, `localhost` redirect).
- [ ] Discord: global command registration of all twelve commands; user install in a DM and in a guild without the bot; button ownership and `/eve-logout` unlinking.
- [ ] Notifications: the [Phase 6 notification checks](../development/testing.md#phase-6-notification-checks), including `50278` after uninstall and `50007` after a block.
- [ ] `/eve-delete-account`: confirm, cancel, a press by another user (refused), and that `/eve-profile` and `/eve-list-alerts` show nothing afterwards.
- [ ] Compose with a real env file: `SMOKE_ENV_FILE=/path/to/real.env bash scripts/compose-smoke.sh` (runs `/healthz`, `/readyz`, `/metrics` and the graceful stop).
- [x] Restore drill on the deployed host ([backup and restore](backup-restore.md)): passed 2026-12-20 on the migrated production data (4 s, all checks including migration checksums). The real-credential and full-size drills remain open in the lists above and in [disaster recovery](disaster-recovery.md).

## 3. Tag and deploy
1. Merge the release pull request to `main` after the gates and live checks.
2. Move the `Unreleased` entries of `CHANGELOG.md` under `## 0.1.0 — <date>`. `Cargo.toml` already says `0.1.0`.
3. Tag: `git tag -a v0.1.0 -m "EVE Companion 0.1.0"` and push the tag.
4. Wait for the tag workflow and deploy with Compose as in [registry deployment](deployment.md#registry-deployment). Set `EVE_COMPANION__APP__ENVIRONMENT=production` and a user agent with a contact.

## 4. Rollback
Follow [upgrade and rollback](deployment.md#upgrade-and-rollback). `0.1.0` is the first release, so rolling back means stopping the service. Phase 8 adds no migration.

## Private candidates and container publication

With owner approval, push an annotated candidate tag such as `v0.1.0-rc.1` on the reviewed commit for private live testing. Reserve `v0.1.0` for the completed checklist above. Never move a published tag. Increment the candidate number for a code change.

The CI workflow runs again on a version tag. It accepts the workspace version prefixed with `v`, optionally followed by `-rc.N` for positive integer N. After all jobs pass, the publish job loads the image saved by the Compose smoke job and pushes only that tag to `ghcr.io/kaije5/eve-discord` using the job's package write permission. Keep the package private and restrict version tag creation to trusted maintainers. Application secrets stay on the host. Check the Actions summary for the immutable digest and follow [registry deployment](deployment.md#registry-deployment) for either candidate or stable tags.

## Upgrade from `v0.1.0-rc.5` to L02 (`v0.1.0-rc.6`)

Prepared and executed 2026-12-28: tagged `v0.1.0-rc.6`, image digest `sha256:5fed9a9624801cb0141d14907061af58085337006fdd4d1840d8cf6ee796539e`, deployed 17:36 CET. Production runs `v0.1.0-rc.5` (migrations 1, 2, 3, 10, 20). L02 adds migrations `0030`, `0031`, `0040`–`0045` and `0050` (P08 planner, L01 fill-in, L02 Today). The migrations are forward-only: after they run, rc.5 cannot start on that database.

**Evidence gathered before the window**

- Main at `d9a2d1e` passed CI (run 52325698152). Release gates in section 1 run again on the tag.
- Fresh backup `backups/companion-20261228T160800Z.dump` (3.5 MB, checksum verified) and `DRILL=1 scripts/restore.sh` passed in 5 s: 5 migrations, newest 20, 67 tables, checksums match.
- Rehearsal: the same backup restored to a scratch database, then migrations `0030`–`0050` applied one by one with `ON_ERROR_STOP` in single transactions. All succeeded, 86 tables. This used `psql`, not the application's migrator, so run the real start on a restored copy too if you want the SQLx path proved (optional).
- New configuration keys are optional and default off. The existing environment file starts the new image unchanged. New modules (planning, industry sub-flags) stay off until you enable them.

**Steps (owner decides each)**

1. Merge release content to `main` (done: `d9a2d1e`). Tag: `git tag -a v0.1.0-rc.6 -m "L02"` on the reviewed commit and push. Never move a published tag.
2. Wait for the tag workflow and copy the image digest.
3. Take a final backup immediately before the switch: `COMPANION_ENV_FILE=$HOME/.config/eve-companion/production.env COMPOSE="docker compose --env-file $COMPANION_ENV_FILE -p eve-companion" bash scripts/backup.sh ./backups`. Copy it off the host. Record the old digest `sha256:220b14f7ca77e74f78ebb2a2dcf44af031df62fa557d1e063ef729f7ff4b1584`.
4. Check out the tag in the project directory, then follow [registry deployment](deployment.md#registry-deployment) with the new digest. Migrations apply at start.
5. Verify `/readyz`, all three services healthy, the Today page and a `/eve-profile` command. Confirm `_sqlx_migrations` shows versions up to 50, all successful.

**Rollback.** Stop the application, restore the final backup with `scripts/restore.sh` into a new database, select a fresh Redis namespace, set `COMPANION_DB_NAME`, and start the old digest above (see [backup and restore](backup-restore.md)). Activity after the backup is lost, so do not start the new image until the backup is copied.
