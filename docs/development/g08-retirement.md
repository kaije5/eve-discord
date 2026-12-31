# G08 retirement gate and change set

<<<<<<< HEAD
Status 2026-12-31: **G08 is in progress and the gate is not open.** Rust is not retired: the removal exists only as a draft pull request and is not merged. This document holds the gate, the evidence gathered so far and the exact change that follows when the gate opens. The plan is [G08](../superpowers/plans/2026-12-28-go-migration.md#g08--retire-rust-and-reopen-the-production-loop). Nothing here authorises a deployment, a deletion of data or a merge.
=======
Status 2026-12-31: **G08 is in progress and the gate is not open.** Rust is not retired. This document holds the gate, the evidence gathered so far and the exact change that follows when the gate opens. The plan is [G08](../superpowers/plans/2026-12-28-go-migration.md#g08--retire-rust-and-reopen-the-production-loop). Nothing here authorises a deployment, a deletion of data or a merge.
>>>>>>> origin/main

## Gate: what must be true before the Rust removal change merges

| # | Criterion | State on 2026-12-31 | Earliest it can hold |
|---|---|---|---|
| 1 | Go has served production for at least one full day, and each critical recurring workflow has had one successful run ([plan G07 step 6](../superpowers/plans/2026-12-28-go-migration.md#operator-sequence)) | **Not met.** Go started `2026-12-31 00:15 CET` (`eve-go-companion`, image `ghcr.io/kaije5/eve-discord-go@sha256:38f0a8f4e1d6039bf417c7fa2790ad088fffa5656cb9c0c06a7772d8535cc57a`, tag `go-v0.1.0-rc.3`). Seen succeeding since start: `SampleMonitoring`, `RunRetention`, `ColoniesReminderTick`, `ContractsReminderTick`, `SyncStaticData`, `grants.rotate_keys` (41 executions, 0 failed at 00:45 CET). Not yet seen: a market collection and a new alert crossing, a private test DM, blocked-recipient behaviour, a first grant sync after fresh consent. These need real use by the owner (every grant is `needs_reauth` by design) | `2027-01-01 00:15 CET` for the full day, later if the live checks are not done |
| 2 | A fresh Go-era backup, an isolated restore and a Redis reconstruction pass with no live send and no credential in the copy | **Passed once** at 00:30 CET (below). Repeat on the last day of the window so the evidence is fresh when the removal merges | Repeat at the end of the window |
| 3 | The operator can deploy, recover and diagnose from the Go release alone | **Partly.** The restore and the rebuild ran from a Go-only build (`go build`, no Rust tool called). Deploying from the published image alone is how G07 ran. The removal change repoints `compose.yaml`, the runbooks and the release tags at the Go stack; a clean-checkout run without Rust proves them | With the removal change |
| 4 | Rollback artifacts are kept for a documented window | **Window not yet set by the owner.** Proposal: keep every artifact below until 7 days after criterion 1 holds, and never delete them in a G08 change | Owner decision |
| 5 | Every Rust test has a disposition (`bash scripts/go-coverage.sh retire` exits 0) | **Not met: 819 of 1,874 rows are still `unported`** (1,053 `passed`, 2 `removed`). Deleting the Rust tests first would silently drop expected cases. Group dispositions by file are allowed by G00.4 if each carries a rationale (ported Go test, covered by a recorded scenario in `contracts/parity/golden`, or Rust-only infrastructure) | Review work, independent of the clock |
| 6 | The Go-only checks have run green on `main` as the required check before `ci.yml` is removed | **Prepared** (`go-required` job, this change). It has not run on GitHub; the first run is this change's pull request | After this change merges |
| 7 | Go vulnerability scan is enforced (`VULN_ENFORCE=1`), replacing `cargo audit` | **Not met: `govulncheck` v1.1.4 finds 34 reachable advisories in the CI run** (47 on a local Go 1.24.4 run): standard library `net/http`, `crypto/tls`, `crypto/x509`, `net/url` and others with fixes only in a newer Go release, `go-redis` 9.7.0 (fixed in 9.7.3), `golang.org/x/text`, and a pgx advisory on dollar-quoted placeholders (GO-2026-5004). The production image `go-v0.1.0-rc.3` is built from this toolchain. The job reports and does not fail until a toolchain and dependency upgrade is released | Needs an upgrade change, a new release candidate and an owner-approved redeploy; independent of the clock |
| 8 | The owner approves the removal change | Open | After 1 to 7 |

Criteria 5 and 6 can progress now. Criterion 7 needs a separate upgrade release. Criteria 1, 2 (repeat) and 4 depend on time and on the owner.

### Rollback artifacts to keep (read-only for G08)

Nothing in a G08 change or script deletes, rewrites or moves these. Paths are on `HACKTOP`; contents are not in the repository.

| Artifact | Where | Check |
|---|---|---|
| Original Rust-era database `eve_companion` | PostgreSQL in `eve-companion-postgres-1` | present 2026-12-31 |
| Rust image | `ghcr.io/kaije5/eve-discord@sha256:5fed9a9624801cb0141d14907061af58085337006fdd4d1840d8cf6ee796539e`, stopped container `eve-companion-companion-1` | `podman ps -a` |
| Cold volume copies | `~/.local/share/eve-g07-cutover/backups/cold-eve-companion-postgres.tar`, `cold-eve-companion_redis-data.tar` | `sha256sum -c cold.sha256` passed 2026-12-31 |
| Two final dumps of the Rust-era database | `~/.local/share/eve-g07-cutover/backups/companion-20261230T231003Z.dump`, `…T231706Z.dump` (+ `.sha256`) | both checksums re-computed 2026-12-31 and equal |
| Older Rust-era dump | `~/eve-discord-backups/companion-20261220T200652Z.dump` | present |
| Rust env, keys, cutover reports | `~/.local/share/eve-g07-cutover/run`, `reports` | present; **contain secrets, never copy into the repository** |
| Git history and a Rust tag | create `rust-l02-final` on the last commit that holds the Rust tree, when the removal merges | not yet created |

## Evidence gathered 2026-12-31 (G07 verified independently)

All of this was read or recomputed on the host; none of it was taken from a summary.

- Services: `eve-companion-postgres-1` and `eve-companion-redis-1` healthy, `eve-go-companion` up since 00:15:26 CET, Rust container exited, user unit `eve-companion-boot.service` enabled. The live Go database is `eve_cutover_1` (14 migrations, newest 50). The original `eve_companion` is still present.
- Checksums: `sha256sum -c cold.sha256` OK for both cold tarballs; both Rust-era dumps match their `.sha256` files.
- ISK: the 22 ISK-like columns in the G07 report (`isk-original.txt`, taken on the Rust database) equal the sums now in the live Go database (`finance_journal.amount` 25,772,454,695 hundredths over 253 rows, `finance_lots.unit_cost` 7,313,668,538 over 119, `finance_sales.unit_price` 5,822,607,670 over 141, the rest 0). 22 columns compared, 0 differences.
- Go log: no `ERROR` or `WARN` line in the first 20 minutes; 41 job executions, 0 failed.

### Fresh Go backup, isolated restore, Redis reconstruction (2026-12-31 00:30 to 00:45 CET)

1. **Backup.** Read-only `pg_dump --format=custom` of `eve_cutover_1` through `podman exec` into a `0700` directory: `companion-go-20261230T233012Z.dump`, 4,238,050 bytes, sha256 `2820b44e1ed1565f220d5a3f41ce7e9a1d174cae4c40a0ce20e6c9c11bdc6c20`. It was listed and read back in full (the checks of `scripts/backup.sh`). Live services were not stopped, restarted or written to.
2. **`bash scripts/verify-go-recovery.sh DUMP LIVE_FINGERPRINT`** (new in this change) against that dump, in a throwaway PostgreSQL 17 and Redis 7.4 on random loopback ports with a placeholder password and no env file read:
   - `scripts/restore.sh` accepted it: checksum, 14 migrations (newest 50), every migration checksum equal to the shipped file, sequences, foreign keys.
   - Fingerprint of the copy against the live database: 94 tables and 22 ISK columns. The only differences are tables the running workers write (`job_executions`, `outbox`, `monitoring_buckets`, `monitoring_bucket_series`; one to five rows, taken minutes after the dump). Every other table and every ISK sum is equal.
   - **Scrub:** `DELETE FROM grants_grants` on the copy (1 sealed grant); no credential column holds data. The real sealing key was never present.
   - Go started on the scrubbed copy with a fresh Redis namespace, a placeholder key, a closed ESI address, a placeholder Discord token and no Discord public key: `/readyz` 200, `/healthz` 200, an anonymous call to `/api/v1/me` 401, no Discord send, no secret in the log.
   - **Redis reconstruction:** `FLUSHALL`, start again: ready, 8 keys rebuilt under the namespace from PostgreSQL, completion guards intact, no republished work, no send.
   - A start with an empty encryption key refuses and prints no secret.
   - Result `VERIFY: all checks passed`, 24 s.
3. **Not covered:** a restore of the real sealed grants (needs the key; the owner's step after the window), restore time on a larger database (this one is 48 MB) and restoring on another host.

## Go-only expected cases (this change)

- **Recorded Rust results.** `contracts/parity/golden/<scenario>.json` holds the normalised result of the pinned Rust reference (`v0.1.0-rc.6` plus the clock seam) for each of the 19 scenarios, recorded with `PARITY_RECORD=1` on 2026-12-31 (strict, no tolerated gap, 5 min 21 s). `TestGoMatchesRecordedRustReference` runs every scenario on Go and compares with them; it needs no Rust and passed (2 min 42 s). While the Rust build exists, `TestParityWithRust` also fails if a golden file differs from a fresh Rust run.
- **Frozen reference inputs.** `contracts/frozen/rust-config-keys.txt` (83 keys), `rust-dynamic-statements.txt` (22 ids) and `rust-tests.txt` (1,874 test ids), and the SDE fixtures in `contracts/fixtures/sde`, replace reads of `apps/`, `crates/` and `modules/` in the Go tests. Each frozen file has a drift test that runs only while the Rust sources exist.
- **Single required check.** `go-required` in `.github/workflows/go.yml` aggregates `go`, `web`, `docs`, `schema`, `vulncheck`, `parity` and `compose-smoke`. A test fails when a job is added and not aggregated.

<<<<<<< HEAD
## The change set of the removal pull request (draft, prepared 2026-12-31)

Opened as a **draft** on its own branch, stacked on the Go-only checks change, so it can be reviewed now and merged only when the gate holds. It contains nothing else. It is draft pull request #77. Clean-checkout verification (no Rust directory or tool, `CI=true`): `go vet`, import check, `go test -race -count=1 ./...` 112 packages ok and 0 failed, `check-docs.sh`, `go-coverage.sh check`, schema check, web `typecheck`, `test` and `build`.

**Removed:** `apps/companion`, `crates/`, `modules/`, `vendor/`, `Cargo.toml`, `Cargo.lock`, `rust-toolchain.toml`, `rustfmt.toml`, `contracts/rust-reference/`, `contracts/parity/rust/`, `scripts/parity-rust.sh`, the Rust `Dockerfile` and `compose.yaml`, `.github/workflows/ci.yml`, the `parity` job, the Rust-source tests and Rust launcher of the Go parity harness, the Rust-only scripts, Rust rules in `AGENTS.md`. Documentation that names `cargo` is marked as history, not rewritten.

**Kept and checked from a clean checkout without Rust:** `apps/web` and its build; `migrations/` and `sql/` (one shared history); `backend/` and its Docker build; `contracts/` including `frozen/`, `fixtures/`, `parity/golden`, `parity/scenarios`, `coverage.csv`, `sql/`; `scripts/backup.sh`, `restore.sh`, `verify-go-recovery.sh`, `rehearse-cutover.sh`, `go-*`; every ADR and historical specification (amended, not deleted); the `cutover` tool.

**Replaced:** `compose.go.yaml` becomes `compose.yaml` (project name and volumes unchanged); the image tag series stays `go-v*`; the required check becomes `go-required`; `cargo audit` becomes `govulncheck`; the Rust parity comparison becomes `TestGoMatchesRecordedRustReference`.
=======
## The change set of the removal pull request

Opened as a **draft** on its own branch so it can be reviewed now and merged only when the gate holds. It contains nothing else.

**Removed:** `apps/companion`, `crates/`, `modules/`, `vendor/`, `Cargo.toml`, `Cargo.lock`, `rust-toolchain.toml`, `rustfmt.toml`, `contracts/rust-reference/`, `contracts/parity/rust/`, `scripts/parity-rust.sh`, the Rust `Dockerfile` and `compose.yaml`, `.github/workflows/ci.yml`, the `parity` job and the Rust-source tests of the Go build, the Rust-only scripts, Rust rules in `AGENTS.md`.

**Kept and checked from a clean checkout without Rust:** `apps/web` and its build; `migrations/` and `sql/` (one shared history); `backend/` and its Docker build; `contracts/` including `frozen/`, `fixtures/`, `parity/golden`, `parity/scenarios`, `coverage.csv`, `sql/`; `scripts/backup.sh`, `restore.sh`, `verify-go-recovery.sh`, `rehearse-cutover.sh`, `go-*`; every ADR and historical specification (amended, not deleted); the `cutover` tool.

**Replaced:** `compose.go.yaml` becomes `compose.yaml`; the Go image tag series; the required check becomes `go-required`; `cargo audit` becomes `govulncheck`; the Rust parity comparison becomes `TestGoMatchesRecordedRustReference`.
>>>>>>> origin/main

**Sequence (new required checks before old ones go):**
1. This change merges. `go-required` must be green on at least one `main` push and one pull request.
2. The owner makes `go-required` the required check in repository settings. The repository has no branch protection today, so nothing is retired there.
3. The removal change merges only after the gate holds. It deletes `ci.yml` in the same change, so there is no period with neither.
4. After merge, tag the previous commit `rust-l02-final`, record the Go release digest and the completion decision in [project status](../project-status.md), and open L03 design.

## Commands

```
bash scripts/go-coverage.sh check          # table matches the tests (also without Rust, from contracts/frozen)
bash scripts/go-coverage.sh retire         # gate 5: exit 1 while a row is not dispositioned
bash scripts/verify-go-recovery.sh DUMP [LIVE_FINGERPRINT]   # gate 2
(cd backend && go test -race -count=1 ./...)                  # includes TestGoMatchesRecordedRustReference
```
