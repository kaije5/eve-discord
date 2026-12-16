# Release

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

## 2. Live checks (need the owner's credentials)
These have never run. Each one must pass, or be accepted in writing as a known limitation, before `0.1.0` is tagged:

- [ ] EVE SSO: the Phase 3 list in [project status](../project-status.md#phase-3-not-verified) (PKCE with a client secret, zero-scope login, issuer and lifetimes, `localhost` redirect).
- [ ] Discord: global command registration of all twelve commands; user install in a DM and in a guild without the bot; `/eve-login` through `/eve-logout` end to end.
- [ ] Notifications: the [Phase 6 notification checks](../development/testing.md#phase-6-notification-checks), including `50278` after uninstall and `50007` after a block.
- [ ] `/eve-delete-account`: confirm, cancel, a press by another user (refused), and that `/eve-profile` and `/eve-list-alerts` show nothing afterwards.
- [ ] Compose with a real env file: `SMOKE_ENV_FILE=/path/to/real.env bash scripts/compose-smoke.sh` (runs `/healthz`, `/readyz`, `/metrics` and the graceful stop).
- [ ] Restore drill on the deployed host ([backup and restore](backup-restore.md)).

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
