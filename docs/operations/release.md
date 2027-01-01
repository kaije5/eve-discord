# Release

> **Since G08 ([ADR 0045](../adr/0045-retire-the-rust-backend.md)) the release is the Go image.** Sections that name `cargo`, `v*` tags or the Rust `ci.yml` below record the Rust-era releases (`v0.1.0-rc.1` to `rc.6`) and are history. The current procedure is [Go image publication](#go-image-publication-candidate-for-the-g07-cutover) and, for a window, [the cutover runbook](backup-restore.md#cutover-to-the-go-backend-rehearsed-on-synthetic-data).

Authoritative checklist for releasing EVE Companion. First release: `0.1.0` (the MVP). The owner decides when to tag. No tag, GitHub release or image push happens without that decision.

## 1. Automated gates
Run on the exact commit to be tagged, with throwaway PostgreSQL and Redis (`TEST_POSTGRES_URL`, `TEST_REDIS_URL`, see [testing](../development/testing.md)):

```sh
cd backend
gofmt -l .                      # prints nothing
go vet ./...
go run ./cmd/importcheck .
go test -race -count=1 ./...
cd .. && bash scripts/check-docs.sh && bash scripts/go-coverage.sh check
bash scripts/go-smoke.sh
```

All must pass. CI runs the same gates plus the web suite, the PostgreSQL schema check and `govulncheck`; the aggregate job `go-required` is the required check. (The Rust-era gates were `cargo fmt`, `clippy`, `test`, `build --locked`, `cargo audit` and `compose-smoke.sh`.)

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
2. Move the `Unreleased` entries of `CHANGELOG.md` under the release heading.
3. Tag: `git tag -a v0.1.0 -m "EVE Companion 0.1.0"` and push the tag.
4. Wait for the tag workflow and deploy with Compose as in [registry deployment](deployment.md#registry-deployment). Set `EVE_COMPANION__APP__ENVIRONMENT=production` and a user agent with a contact.

## 4. Rollback
Follow [upgrade and rollback](deployment.md#upgrade-and-rollback). `0.1.0` is the first release, so rolling back means stopping the service. Phase 8 adds no migration.

## Private candidates and container publication

With owner approval, push an annotated candidate tag such as `v0.1.0-rc.1` on the reviewed commit for private live testing. Reserve `v0.1.0` for the completed checklist above. Never move a published tag. Increment the candidate number for a code change.

The CI workflow runs again on a version tag. It accepts the workspace version prefixed with `v`, optionally followed by `-rc.N` for positive integer N. After all jobs pass, the publish job loads the image saved by the Compose smoke job and pushes only that tag to `ghcr.io/kaije5/eve-discord` using the job's package write permission. Keep the package private and restrict version tag creation to trusted maintainers. Application secrets stay on the host. Check the Actions summary for the immutable digest and follow [registry deployment](deployment.md#registry-deployment) for either candidate or stable tags.

## Go image publication (candidate for the G07 cutover)

The Go backend image ([ADR 0040](../adr/0040-go-backend-migration.md)) has its own tag series and its own package, so it can never be confused with a Rust-era release. The Rust tags `v*` and the `ci.yml` publish job were removed in G08.

- **Tag.** `go-vX.Y.Z` or `go-vX.Y.Z-rc.N` (N positive), checked by `scripts/go-release-tag.sh` and tested by `scripts/test-go-release-tag.sh`. Creating and pushing the tag is the owner's decision. It deploys nothing.
- **Gates.** On the tagged commit the Go workflow (`.github/workflows/go.yml`) runs every job, including the replay of the recorded Rust results. The publish job needs `go-required`, which aggregates them.
- **Image.** The publish job pushes the image the smoke test ran, never a rebuild, to `ghcr.io/kaije5/eve-discord-go:<tag>`. Keep the package private. Read the immutable digest from the Actions summary and deploy by digest, never by tag.
- **Cutover binary.** The same job builds `cmd/cutover` from the same commit and uploads it as the artifact `cutover-<tag>`. The summary records its sha256 next to the image digest, as the G07 preconditions require.
- **First publish.** The first push of `go-v0.1.0-rc.1` failed with `error from registry: denied` after the layers uploaded: a new package that is not linked to the repository cannot be created with the workflow token. The image now carries the label `org.opencontainers.image.source`, which links the package on first push. `go-v0.1.0-rc.1` published nothing and is never reused; the next tag is `rc.2`.
- **Published.** `go-v0.1.0-rc.1` published nothing. `go-v0.1.0-rc.3` ran the G07 cutover (digest `sha256:38f0a8f4e1d6039bf417c7fa2790ad088fffa5656cb9c0c06a7772d8535cc57a`, now the rollback target). **`go-v0.1.0-rc.4` is the running version** since 2026-12-31 11:35 UTC: commit `e75efe6`, digest `sha256:8bc8e6cb783d8453103bc85a29bd417761e68d68546e128ffa20147d70211e1b`, tag run `52947250512` (all eight jobs passed). A local build is not a candidate. No stable `go-v0.1.0` exists and the live checklist is not complete ([project status](../project-status.md#g08-completed-by-owner-decision-2026-12-31)).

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

## Go cutover window (rehearsed on synthetic data)

> **One-time procedure, now history** ([ADR 0045](../adr/0045-retire-the-rust-backend.md)). Steps that stop Rust or fall back to the Rust image cannot be followed any more.

> **Status: REHEARSED TWICE ON SYNTHETIC DATA (2026-12-30), NOT ON REAL DATA, NOT AUTHORISED.** It authorises no switch, no tag and no deployment. G07 needs the owner's release decision and the protected rehearsal on a restored copy of real data, which has not happened. The commands, observed outputs and times are in [backup and restore](backup-restore.md#cutover-to-the-go-backend-rehearsed-on-synthetic-data); the reasons are in [ADR 0044](../adr/0044-cutover-ledger-and-retirement.md); the rehearsal is `bash scripts/rehearse-cutover.sh` ([testing](../development/testing.md#cutover-rehearsal-g066)).

**Preconditions (all recorded, none assumed).** G06.1 to G06.4 signed off ([G06 exit report](../development/g06-exit-report.md): they are not yet). The candidate image digest and the `cutover` binary were built from the same commit and that commit passed the Go and Rust gates. A protected rehearsal copy was restored and the dry run and the apply were timed on it (**not yet done**). The owner chose the downtime window and the fresh Redis namespace. A restore of a Go-era backup without Rust was shown (done on synthetic data, see below).

**Window**

1. Announce maintenance. Put ingress into maintenance. Stop schedulers and consumers, wait for in-flight work to drain, stop Rust and disable its restart. Write down the last confirmed external effects (the last Discord message and ESI call), for comparison with the uncertain-send count, and the time (downtime starts).
2. Final backup after quiescence, verified, copied off the host (`scripts/backup.sh`). Restore it into a new database (`scripts/restore.sh`, which refuses an altered migration checksum). Keep the original database, Rust image digest, configuration and keys untouched.
3. Dry run of `cutover` on the copy. Compare every count with the rehearsal. Abort on an unexplained difference or a blocker. Accept the uncertain sends only after reading the line.
4. Apply (`-apply -confirm-database <copy> -accept-uncertain`). If interrupted, run the same command again. Record the report.
5. Start Go on the copy with `EVE_COMPANION__DATABASE__REQUIRE_CUTOVER=true`, the fresh namespace, a Go-era encryption key and ingress, external sends, sync and workers still gated. Check `/readyz`, schema diagnostics, auth rejection of old sessions and the zero-legacy-publication report (`companion work-report`: no pending legacy outbox row, nothing running). The start itself finishes owed character removals and grant purges: confirm `grants_pending_purges` and `accounts_pending_removals` are empty, or that each remaining row has a reason.
6. Open once, in stages: controlled sign-in and reauthorisation, scheduler, workers, delivery. Check the first successful sync after consent, a new market crossing, one private test DM, blocked-recipient behaviour, Today refresh, a backup and worker progress. Confirm no Rust process rejoined.
7. Observe for at least one full day and one successful run of each critical recurring workflow before Rust is retired (G08). After the window is accepted, remove `REQUIRE_CUTOVER` from the Go environment, so that a later restore with a fresh namespace starts.

**Abort criteria** (any one stops the rollout): a cross-workspace read, an ISK difference, a duplicate send, an unbounded backlog, a lost purge, a failed backup or restore, a blocker the dry run did not show, a `work after the fence` refusal, or a marker that names the wrong namespace. Before Go has accepted a write or sent anything, roll back to the original database and Rust image with another unused Redis namespace (rehearsed: [abort and rollback](backup-restore.md#abort-and-rollback)). After Go has written, do not point Rust at the copy; prefer a forward fix.

**Fallback.** The original database, the Rust image digest (`sha256:5fed9a96…` at rc.6, from [deployed baseline](../../contracts/deployed-baseline.md)), the Rust configuration and keys, and the final backup are untouched until G08. The legacy Redis namespace is never written by the tool.

**What was rehearsed, and what was not.** On synthetic data, with disposable containers and the real scripts and binaries: an altered migration checksum (refused by `restore.sh`, the tool and the Go server); the abort run (dry run blocks on uncertain sends, an apply without acceptance changes nothing, the wrong namespace stops Go, the rollback proves the original unchanged); the successful switch (dry run, apply, repeat, Go ready, work report, no legacy publication); a missing encryption key; a failed carried purge that stays owed and finishes at the next start; an uncertain send never resent (also shown in process with a fake Discord that counts messages); a job committed before acknowledgment that never runs again; a fresh Redis after the reset; a Go-era backup restored with no Rust. Downtime on the synthetic copy was 3.1 s. **Not rehearsed:** anything on real data (sizes, timings, real Redis key layout, unknown event types), the candidate image, live Discord, EVE SSO and ESI, and the retention and monitoring jobs Go does not yet run. The full list is under [not proved yet](backup-restore.md#not-proved-yet).

**What the owner must provide and approve for the protected rehearsal copy** (nothing has been created or requested): an explicit approval to restore one recent production backup into a protected, access-limited, disposable database for rehearsal only; a place for it that is not the production host's database or backups directory; agreement on who may see counts (never rows) from it; the rule that the Go rehearsal never starts with live Discord or ESI credentials and never sends; and a deadline by which the copy is dropped.
