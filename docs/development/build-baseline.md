# Build baseline at L02 (G00.5)

Measured 2026-12-28 on the development machine for the [Go migration](../superpowers/plans/2026-12-28-go-migration.md). This is the Rust control for the G04 comparison. It is not a release benchmark.

## Host

| Item | Value |
|---|---|
| CPU | Intel Core i7-8665U, 8 threads |
| Memory | 15 GiB |
| Disk | NVMe ext4 (target dir on `/home`, not tmpfs) |
| OS | Linux 6.12.111 (Debian 13) |
| Toolchain | rustc/cargo 1.99.1 (`rust-toolchain.toml`), Go 1.24.4 installed for later |
| Flags | dev profile, `--locked`, no sccache, no shared target dir, default linker |
| Commit | `d924538` (L02 plus migration docs; Rust sources identical to `5689385`) |
| Contention | Nothing else building. Other worktrees idle. Load not otherwise controlled. |

## Command

```
BENCH_TARGET_DIR=<empty dir on disk> bash scripts/bench-build.sh rust 5
```

Each edit case appends a comment line to `modules/market-alerts/src/domain.rs` first, then restores the file. Dependencies are fetched and the focused test and binary are built once before the timed loop.

## Results (seconds)

| Case | Command | Runs | Median | Slowest |
|---|---|---|---|---|
| Cold check (empty target, downloads present) | `cargo check -p companion --locked` | 1 | 85.06 | 85.06 |
| Edit, then check | same | 5 | 0.96 | 1.26 |
| Edit, then focused test (6 tests executed) | `cargo test -p market-alerts --lib --locked domain::` | 5 | 1.74 | 1.81 |
| Edit, then runnable debug binary | `cargo build -p companion --locked` | 5 | 2.98 | 3.29 |

Target directory after the run: 6.4 GiB (check, test and build artifacts together).

## Limits

- Cold check ran once, not five times. Two earlier runs on a RAM-backed `/tmp` gave 72.66 s; they are discarded because the plan excludes RAM-backed copies.
- The edit is comment-only in a leaf module. A change to `kernel` or a type used across modules recompiles far more. Add that case in G04.3.
- Not measured: fresh worktree with warm shared cache, two simultaneous worktrees, full workspace test run, release build, CI time. The earlier 7.3 s cached-checkout figure is an experiment, not a baseline.
- Database-backed tests were not run (they need PostgreSQL and Redis).
- Proposed G04.4 budgets: 15 s cached fresh-worktree check, 5 s edited focused test, 10 s warm runnable build. The Rust control already meets the last two for a leaf edit; the first needs a shared cache.
