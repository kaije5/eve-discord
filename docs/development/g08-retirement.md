# G08 retirement gate and change set

Status 2026-12-31: **G08 is in progress and the gate is not open.** Rust is not retired: the removal exists only as a draft pull request and is not merged. This document holds the gate, the evidence gathered so far and the exact change that follows when the gate opens. The plan is [G08](../superpowers/plans/2026-12-28-go-migration.md#g08--retire-rust-and-reopen-the-production-loop). Nothing here authorises a deployment, a deletion of data or a merge.

## Gate: what must be true before the Rust removal change merges

| # | Criterion | State on 2026-12-31 | Earliest it can hold |
|---|---|---|---|
| 1 | Go has served production for at least one full day, and each critical recurring workflow has had one successful run ([plan G07 step 6](../superpowers/plans/2026-12-28-go-migration.md#operator-sequence)) | **Not met.** Go started `2026-12-31 00:15 CET` (`eve-go-companion`, image `ghcr.io/kaije5/eve-discord-go@sha256:38f0a8f4e1d6039bf417c7fa2790ad088fffa5656cb9c0c06a7772d8535cc57a`, tag `go-v0.1.0-rc.3`). Seen succeeding since start: `SampleMonitoring`, `RunRetention`, `ColoniesReminderTick`, `ContractsReminderTick`, `SyncStaticData`, `grants.rotate_keys` (41 executions, 0 failed at 00:45 CET). Not yet seen: a market collection and a new alert crossing, a private test DM, blocked-recipient behaviour, a first grant sync after fresh consent. These need real use by the owner (every grant is `needs_reauth` by design) | `2027-01-01 00:15 CET` for the full day, later if the live checks are not done |
| 2 | A fresh Go-era backup, an isolated restore and a Redis reconstruction pass with no live send and no credential in the copy | **Passed once** at 00:30 CET (below). Repeat on the last day of the window so the evidence is fresh when the removal merges | Repeat at the end of the window |
| 3 | The operator can deploy, recover and diagnose from the Go release alone | **Partly.** The restore and the rebuild ran from a Go-only build (`go build`, no Rust tool called). Deploying from the published image alone is how G07 ran. The removal change repoints `compose.yaml`, the runbooks and the release tags at the Go stack; a clean-checkout run without Rust proves them | With the removal change |
| 4 | Rollback artifacts are kept for a documented window | **Window not yet set by the owner.** Proposal: keep every artifact below until 7 days after criterion 1 holds, and never delete them in a G08 change | Owner decision |
| 5 | Every Rust test has a disposition (`bash scripts/go-coverage.sh retire` exits 0) | **Not met: 819 of 1,874 rows are still `unported`** (1,053 `passed`, 2 `removed`). Deleting the Rust tests first would silently drop expected cases. Group dispositions by file are allowed by G00.4 if each carries a rationale (ported Go test, covered by a recorded scenario in `contracts/parity/golden`, or Rust-only infrastructure) | Review work, independent of the clock |
| 6 | The Go-only checks have run green on `main` as the required check before `ci.yml` is removed | **Met except the owner's setting.** PR #76 (merged by the owner 2026-12-31 00:11Z as `cd205a9`) ran `go-required` green on the pull request, including the `parity` job that re-ran the pinned Rust reference and confirmed every golden file (14 min). The `Go` workflow on the `main` push `cd205a9` also finished green (run 52868297167). The owner must still make `go-required` the required check in repository settings | Owner setting |
| 7 | Go vulnerability scan is enforced, replacing `cargo audit` | **Fixed in this change, pending release and owner-approved redeploy.** Before: `govulncheck` finds 47 reachable advisories on Go 1.24.4 (34 in the CI run, which uses a different scanner and database snapshot): 43 in the standard library (`net/http`, `net/textproto`, `net/url`, `net`, `crypto/tls`, `crypto/x509`, `encoding/asn1`, `encoding/pem`, `encoding/xml`, `os/exec`; the latest fix needed is Go 1.26.12), `go-redis` 9.7.0 (GO-2025-3540, fixed in 9.7.3), `golang.org/x/text` 0.21.0 (GO-2026-5970 in 0.39.0, GO-2026-6629 in 0.41.0) and `pgx` 5.7.2 (GO-2026-5004, fixed in 5.9.2). After: Go 1.26.12, `go-redis` 9.7.3, `x/text` 0.41.0, `pgx` 5.9.2 (and `x/sync` 0.22.0, pulled in by pgx); `govulncheck` v1.11.0 reports **0 reachable advisories**. The `vulncheck` job now fails on any reachable advisory and is part of `go-required`. Production still runs `go-v0.1.0-rc.3`, which has the advisories, until the owner tags a new candidate and approves the redeploy. Details: [Go and dependency upgrade (2026-12-31)](#go-and-dependency-upgrade-2026-12-31) | Release candidate and owner-approved redeploy; independent of the clock |
| 8 | The owner approves the removal change | Open | After 1 to 7 |

Criteria 5 and 6 can progress now. Criterion 7 is fixed in code and needs a separate upgrade release. Criteria 1, 2 (repeat) and 4 depend on time and on the owner.

## Go and dependency upgrade (2026-12-31)

Baseline: `govulncheck` v1.11.0 on Go 1.24.4, `./...` in `backend/`, 47 reachable advisories (full list kept in the pull request). Only the modules that carry an advisory were raised; no other dependency changed.

| Change | From | To | Why |
|---|---|---|---|
| Go toolchain (`go` directive, `golang:<v>-bookworm` builder, CI via `go-version-file`) | 1.24 (built with 1.24.4) | 1.26.12 | 43 standard library advisories; the newest fix (GO-2026-7052, -7051, -7049, -7037, `net/http`) is in 1.26.12. Image, `go.mod` and CI all read the same version |
| `github.com/redis/go-redis/v9` | 9.7.0 | 9.7.3 | GO-2025-3540 (out-of-order replies when `CLIENT SETINFO` times out). 9.7.1 to 9.7.3 are bug fixes; 9.7.3 adds `DisableIdentity` and deprecates the misspelled `DisableIndentity`, neither used here |
| `github.com/jackc/pgx/v5` | 5.7.2 | 5.9.2 | GO-2026-5004 (simple-protocol placeholder confusion with dollar-quoted strings). 5.9.0 requires Go 1.25+, adds protocol 3.2 and skips Describe Portal for cached statements |
| `golang.org/x/text` | 0.21.0 | 0.41.0 | GO-2026-5970 (0.39.0) and GO-2026-6629 (0.41.0) |
| `golang.org/x/sync` (indirect) | 0.10.0 | 0.22.0 | Raised by pgx 5.9.2. `golang.org/x/crypto` left `go.mod` because pgx no longer imports it |
| `govulncheck` in CI | v1.1.4 | v1.11.0 | v1.1.4 cannot load Go 1.26 code ("package requires newer Go version go1.26") |

**Behavior risk reviewed.** The application never selects the simple protocol, `CopyFrom` or `verify-ca`; it uses the pgx pool with the default extended protocol, so pgx behavior changes in 5.8 and 5.9 reach it only through cached prepared statements and the unchanged pool API. The full test suite (112 packages, PostgreSQL 17 and Redis 7.4) and the compose smoke test pass. The application sets no TLS options (no `crypto/tls` use in the code), so outgoing HTTPS calls (Discord, ESI) take the Go 1.26 defaults and the system roots; those defaults were not tested against the live services here (no live Discord or ESI call was made).

**Newer pgx advisories not yet in the Go database.** pgx 5.14.0 and 5.14.1 (2026-12-24 and 12-26) fix three more advisories (`verify-ca` host name check, simple-protocol identifier and `E''` handling, `CopyFrom` field length). `govulncheck` does not report them for 5.9.2 and the application does not use those features, so this change stays at the minimum. Raising pgx to 5.14.1 is a larger step (PostgreSQL 14 support dropped, `LoadTypes` naming) and is left to the owner.

**Enforcement.** The `vulncheck` job fails on a reachable advisory. Checked by running the pinned scanner on a branch-local copy with go-redis set back to 9.7.0: it reported GO-2025-3540 and exited non-zero (`go run` returns 1); `go.mod` and `go.sum` were then restored and `go mod tidy -diff` was clean.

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

## The change set of the removal pull request (draft, prepared 2026-12-31)

Opened as a **draft** on its own branch, stacked on the Go-only checks change, so it can be reviewed now and merged only when the gate holds. It contains nothing else. It is draft pull request #77. Clean-checkout verification (no Rust directory or tool, `CI=true`): `go vet`, import check, `go test -race -count=1 ./...` 112 packages ok and 0 failed, `check-docs.sh`, `go-coverage.sh check`, schema check, web `typecheck`, `test` and `build`.

**Removed:** `apps/companion`, `crates/`, `modules/`, `vendor/`, `Cargo.toml`, `Cargo.lock`, `rust-toolchain.toml`, `rustfmt.toml`, `contracts/rust-reference/`, `contracts/parity/rust/`, `scripts/parity-rust.sh`, the Rust `Dockerfile` and `compose.yaml`, `.github/workflows/ci.yml`, the `parity` job, the Rust-source tests and Rust launcher of the Go parity harness, the Rust-only scripts, Rust rules in `AGENTS.md`. Documentation that names `cargo` is marked as history, not rewritten.

**Kept and checked from a clean checkout without Rust:** `apps/web` and its build; `migrations/` and `sql/` (one shared history); `backend/` and its Docker build; `contracts/` including `frozen/`, `fixtures/`, `parity/golden`, `parity/scenarios`, `coverage.csv`, `sql/`; `scripts/backup.sh`, `restore.sh`, `verify-go-recovery.sh`, `rehearse-cutover.sh`, `go-*`; every ADR and historical specification (amended, not deleted); the `cutover` tool.

**Replaced:** `compose.go.yaml` becomes `compose.yaml` (project name and volumes unchanged); the image tag series stays `go-v*`; the required check becomes `go-required`; `cargo audit` becomes `govulncheck`; the Rust parity comparison becomes `TestGoMatchesRecordedRustReference`.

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
