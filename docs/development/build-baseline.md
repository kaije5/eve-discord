# Build baseline: Rust control (G00.5) and Go measurement (G04.3)

Measured on the development machine for the [Go migration](../superpowers/plans/2026-12-28-go-migration.md). The first part is the L02 Rust control recorded in G00.5; the second part is the G04.3 run of Go and Rust with one script and one method. The decision that follows from it is in [G04.4](#decision-g044). This is a development-iteration benchmark, not a release benchmark.

## Host and method

| Item | Value |
|---|---|
| CPU | Intel Core i7-8665U, 8 threads |
| Memory | 15 GiB |
| Disk | NVMe ext4; every build directory under `/home`, never tmpfs (the script refuses tmpfs and ramfs) |
| OS | Linux 6.12.111 (Debian 13) |
| Toolchains | Go 1.24.4 (`GOTOOLCHAIN=local`), rustc/cargo 1.99.1 (`rust-toolchain.toml`) |
| Flags | Go: default `go build` and `go test`, no `-trimpath` unless named, no remote cache. Rust: dev profile, `--locked`, no sccache, default linker |
| Commit | `ec9c55c` for the Go and the Rust runs; `5034fa2` for the Rust separate-target run (the same sources; the script gained one mode) |
| Date | 2026-12-29 |
| Contention | **Not controlled.** The load average was 11.7 when the Go run started, 9.8 for the Rust run and 2.8 for the Rust separate-target run. Eight parallel compile jobs of the benchmark itself account for part of it; low-priority processes of other services on the machine ran throughout. The numbers include the noise of a normal working machine. |

Command (the same script for both languages; it needs `TEST_POSTGRES_URL` and `TEST_REDIS_URL` for the database and full-verification cases):

```
BENCH_DIR=<new dir on disk> bash scripts/bench-build.sh go 5       > go.csv
BENCH_DIR=<new dir on disk> bash scripts/bench-build.sh rust 5     > rust.csv
BENCH_DIR=<new dir on disk> bash scripts/bench-build.sh rust-sep 5 > rust-sep.csv
bash scripts/bench-build.sh summary go.csv                          # median and slowest per case
```

- Every timed command runs in a detached worktree of `HEAD` under `BENCH_DIR`; the script writes nothing to the repository and removes `BENCH_DIR` when it ends. The build caches (`GOCACHE`, `CARGO_TARGET_DIR`) live there too. Module downloads are fetched once, then the network is switched off (`GOPROXY=off`, `CARGO_NET_OFFLINE=true`), so no case includes a download.
- Five repetitions of every case. Cold cases start each repetition from an empty cache.
- **Edits are code, not comments.** Each repetition appends a new unexported function to a leaf module (`marketalerts/domain` for Go, `market-alerts/src/domain.rs` for Rust) or a new exported constant to the kernel market package (an API edit that the dependents must recompile for). A first version of the script appended comments; the Go linker then reused the previous binary (0.1 s builds), which is not a fair edit. The L02 control below was measured with comment-only edits and is **not comparable** with this table.
- Tests are forced to execute: a test case counts the tests it ran and fails when a filter ran none or any test was skipped or failed (Go: `go test -count=1 -v` output, Rust: the `test result` line). Executed: Go 14 tests (`marketalerts/domain`), 32 (`marketalerts/application`), 5 database-backed tests (`marketalerts/adapters/pgstore`), 59 packages in the full run (17 have no tests); Rust 6 tests (`market-alerts`, filter `domain::`).
- Compiler time and execution time are separated where the toolchain allows: Go `edit-test-compile` is `go test -c`, `edit-test-run` is the test binary alone, `edit-test-total` is plain `go test`; the full run is split into `full-compile` (`go test -race -run '^$' ./...`, which builds and starts every test binary and runs no test) and `full-run`. Rust reports only the total, which includes compile and link.
- Database setup is not part of the compile or the run of the domain tests. For the database-backed tests the run time includes the creation and migration of one private database per test: the fastest test takes 0.20 s, which is the floor per test. The suite-level split of database time was not measured.

## Results (seconds, median and slowest of 5 runs; pairs have 10 rows)

### Go

| Case | Command | Median | Slowest |
|---|---|---|---|
| Empty cache, downloads present: build | `go build ./...` | 20.53 | 22.59 |
| Empty cache, downloads present: vet | `go vet ./...` | 23.98 | 25.73 |
| Fresh worktree, warm cache: build | `go build ./...` | 2.33 | 2.47 |
| Fresh worktree, warm cache: vet | `go vet ./...` | 1.50 | 1.68 |
| Fresh worktree, warm cache, `-trimpath` cache | `go build -trimpath ./...` | 0.76 | 0.83 |
| Leaf edit, then build | `go build ./...` | 1.24 | 1.27 |
| Kernel API edit, then build | `go build ./...` | 1.22 | 1.33 |
| Leaf edit, focused tests: compile / run / total | `go test -c`; test binary; `go test -count=1` | 0.48 / 0.01 / 0.40 | 0.51 / 0.01 / 0.75 |
| Kernel API edit, then application tests (32 tests) | `go test -count=1 ./internal/modules/marketalerts/application` | 0.47 | 0.57 |
| Leaf edit, database tests (5): compile / run | `go test -c`; test binary with PostgreSQL | 0.96 / 1.12 | 1.19 / 1.38 |
| Leaf edit, then runnable binary | `go build -o companion ./cmd/companion` | 1.23 | 1.26 |
| Kernel API edit, then runnable binary | same | 1.15 | 1.33 |
| Full verification, formatting | `gofmt -l .` | 0.09 | 0.49 |
| Full verification, vet | `go vet ./...` | 1.29 | 1.66 |
| Full verification, boundaries | `go run ./cmd/importcheck .` | 0.47 | 0.65 |
| Full verification, tests, compile only (race) | `go test -race -count=1 -run '^$' ./...` | 14.95 | 15.11 |
| Full verification, tests, all (race, PostgreSQL, Redis) | `go test -race -count=1 ./...` | 53.82 | 55.17 |

Sizes: the cache after one cold `go build ./...` is 217 MiB; after priming build, vet, three test binaries and the binary, 241 MiB; after the edit cases (many variants of the edited packages), 533 MiB. The runnable binary is 18,734,148 bytes (about 17.9 MiB, with symbols; a default build).

### Rust (the same scenario)

| Case | Command | Median | Slowest |
|---|---|---|---|
| Empty target, downloads present: check | `cargo check -p companion --locked` | 82.28 | 86.86 |
| Fresh worktree, warm shared target: check | same | 36.02 | 39.08 |
| Leaf edit, then check | same | 12.05 | 16.54 |
| Kernel API edit, then check | same | 13.84 | 18.68 |
| Leaf edit, then focused tests (6 tests), after an API edit | `cargo test -p market-alerts --lib --locked domain::` | 11.21 | 12.78 |
| Kernel API edit, then focused tests | same | 7.31 | 10.80 |
| Leaf edit, then runnable debug binary | `cargo build -p companion --locked` | 17.73 | 27.05 |
| Kernel API edit, then runnable debug binary | same | 17.81 | 28.85 |

Sizes: the target directory after one cold check is 1.1 GiB; after priming (check, test build, binary) 6.2 GiB; after the edit cases 7.9 GiB. The debug binary is 411,789,104 bytes (393 MiB). Full verification (clippy, `cargo test --workspace`) was **not** measured for Rust; the CI run time is the only figure.

The focused-test case follows a kernel edit in the same worktree, so its first compile also rebuilds the kernel for the test profile. A leaf-only edit in a worktree with an undisturbed cache (repetitions 2 to 5 of the separate-target run below) took 2.3 to 4.6 s; the first repetition took 7.9 s and 26.6 s.

### Two worktrees at once

| Case | Go median / slowest | Rust median / slowest |
|---|---|---|
| Focused test edit, one worktree after the other | 0.41 / 0.54 | 49.67 / 56.56 (one shared target) · 2.99 / 26.56 (separate targets) |
| Focused test edit, both at the same time | 0.51 / 0.56 | 50.18 / 98.06 (one shared target) · 4.24 / 5.72 (separate targets) |
| Runnable binary edit, one after the other | 1.16 / 1.30 | not run |
| Runnable binary edit, both at the same time | 1.45 / 1.58 | not run |
| Two brand-new worktrees building at the same time | 4.06 / 4.83 each | not run |

Cache contention:

- **Go:** one `GOCACHE` is safe to share and is content-addressed, so the second worktree reuses everything that does not depend on its path. Running two at once costs about 25% per command (0.41 to 0.51 and 1.16 to 1.45) on 8 threads. A fresh worktree rebuilds the packages of its own module because the path is part of the cache key; with `-trimpath` it does not, and the fresh build falls from 2.33 s to 0.76 s. Two fresh builds at the same time take 4.06 s each, against 2.33 s alone, so the pair finishes sooner than two in a row (4.06 s against 4.66 s) but the gain is small.
- **Rust with one shared target directory:** worktrees at different paths have different fingerprints for the workspace crates. Each switch rebuilt the workspace for the worktree that was not last used: one of the two edits took about 50 s while the other took 2.6 to 8 s, whether the two ran one after the other or at once (slowest 98 s). The shared directory removes the benefit of the cache for alternating worktrees.
- **Rust with a target directory per worktree:** the best case. 2.99 s one after the other and 4.24 s at once (+42%), but each worktree owns 6.2 GiB and a cold first build.

## Budgets (G04.4) against the measurements

| Budget | Go | Rust |
|---|---|---|
| 15 s cached fresh-worktree check | **Met.** Build 2.33 s, vet 1.50 s (slowest 2.47 s and 1.68 s). | **Missed.** 36.02 s median, 39.08 s slowest, with one shared target. |
| 5 s edited focused test | **Met.** 0.40 s (domain), 0.47 s (application after a kernel edit), 2.1 s for database-backed tests (0.96 s compile, 1.12 s run). Slowest 0.75 s, 0.57 s and 2.6 s. | **Missed after a kernel edit** (7.31 s and 11.21 s median; slowest 10.80 s and 12.78 s). Met for a leaf-only edit in an undisturbed cache (2.3 to 4.6 s), not met in the first repetition (7.9 s, 26.6 s). |
| 10 s warm runnable build | **Met.** 1.23 s (leaf edit), 1.15 s (kernel edit); slowest 1.33 s. | **Missed.** 17.73 s and 17.81 s median, 27.05 s and 28.85 s slowest (debug profile). |

Under two simultaneous worktrees every Go budget still holds (focused test 0.51 s, binary 1.45 s, two fresh builds 4.06 s each). Rust holds none of them with a shared target. With a separate target per worktree only the focused-test case was run, and it holds (4.24 s median at once); the other two budgets were not measured in that setup.

### Limits of this comparison

- **The Go service is smaller.** `cmd/companion` today holds the platform, identity and market modules; the Rust `companion` holds all twelve L02 modules. The build and binary figures of Go will grow as G05 adds the other eight. The whole service is compared in G06. Only the matched market scenario is compared here: the same edit sites (`marketalerts/domain` and `market-alerts`, the kernel market package), the same kind of edit and the same budgets.
- **Test counts differ.** Go ran 14 tests in the domain package and 32 in the application package; Rust ran 6 (`domain::`). The Go domain package does not have the same tests as the Rust filter; the execution time is not the point, the compile and link time is.
- **Debug versus default builds.** The Rust figures are dev profile with debug information, the cargo default for iteration; the Go figures are the default `go build`. A Rust release build and an optimised Go build were not measured.
- **Not measured:** Rust full verification (clippy and workspace tests), CI run times, memory use of the compilers, a Go build with a persistent remote cache, a fresh worktree with a cold module cache, laptop power state.
- **Noise.** The run was not isolated (see Contention above). Go ran at a high load average, which if anything makes its numbers worse; the Rust numbers show a wide spread (edit-check 3.5 to 16.5 s), so a median of five is a rough figure there.

## Decision (G04.4)

**Recommendation to the owner: proceed to G05.** This is a recommendation; no G05 work has started.

Evidence for:

- All three budgets are met by Go with a wide margin (fresh-worktree check 3.8 s against 15 s; focused test 0.4 to 2.1 s against 5 s; warm binary 1.2 s against 10 s), and they hold under two simultaneous worktrees on one shared cache. The Rust control misses the fresh-worktree and the warm-build budgets and the focused-test budget after a kernel edit, and with a shared target directory it collapses when two worktrees alternate.
- The first complete workflow works on the real infrastructure (see [project status](../project-status.md)): scheduler, PostgreSQL, outbox, Redis Streams, worker and a controlled Discord and ESI, with one collection for two users, a refusal that blocks one user, a crash that never resends, restart repair and deletion.

Conditions and risks the owner should weigh:

- **The speed advantage is measured on a smaller program.** Expect the cold build and the full verification to grow roughly with code size (cold build 20.5 s and race test run 53.8 s today, for four of twelve modules). Re-measure at the end of G05 with this script; if a budget is missed then, adjust before G06. The budget margin is 4× to 10×, so a doubling of the service stays within budget.
- **Unit tests hid a real defect** (a timestamp written as a string). The contract check of every outbox envelope found it. Keep that check in every module's end-to-end test in G05.
- **The slowest step of verification is the race test run (about 39 s of execution plus 15 s of compile)**, not the compiler. It is within reason today; watch it.
- **Not proved by G04:** the alert commands and rendering (Discord side) are not ported, a real process kill was not tested (the crash is simulated at the database boundary), and the live checks were not run.

Re-estimate of the remaining effort: the earlier 3 to 6 week hypothesis is **not tightened** by this gate, and no date is proposed. What G04 shows: eight modules remain, in five dependency waves (Today last); `contracts/coverage.csv` still lists 1,630 of 1,874 Rust tests as `unported` (244 `passed`); the end-to-end test against the real infrastructure found one defect that the unit tests had hidden (a timestamp written as a string), so each module needs one; build time is no longer the limiting factor, review and integration are. The estimate should be redone after the first wave of G05 from review time and the number of integration defects per module.

## L02 control as first recorded (G00.5, 2026-12-28)

Kept for history. Commit `d924538`, Rust only, dev profile, `--locked`, no shared target, other worktrees idle, load not otherwise controlled. Each edit case appended **a comment line** to `modules/market-alerts/src/domain.rs`, which lets incremental compilation reuse nearly everything, so these figures understate the cost of a real edit and are not comparable with the table above.

| Case | Command | Runs | Median | Slowest |
|---|---|---|---|---|
| Cold check (empty target, downloads present) | `cargo check -p companion --locked` | 1 | 85.06 | 85.06 |
| Edit, then check | same | 5 | 0.96 | 1.26 |
| Edit, then focused test (6 tests executed) | `cargo test -p market-alerts --lib --locked domain::` | 5 | 1.74 | 1.81 |
| Edit, then runnable debug binary | `cargo build -p companion --locked` | 5 | 2.98 | 3.29 |

Target directory after that run: 6.4 GiB. Two earlier runs on a RAM-backed `/tmp` (72.66 s cold) were discarded because the plan excludes RAM-backed copies. The cold check of 82.28 s in this G04.3 run (five repetitions) agrees with the 85.06 s of G00.5.
