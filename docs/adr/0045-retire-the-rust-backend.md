# ADR 0045: Retire the Rust backend

## Status
**Accepted 2026-12-31 by the owner**, who merged the removal change (#77, `8373ae3`) and marked G08 completed. The [retirement gate](../development/g08-retirement.md) had not fully held at that point; the open items are the follow-up list there. This acceptance is the owner's decision, not proof that the gate was met. Amends [ADR 0001](0001-rust-and-tokio.md), [ADR 0019](0019-vendored-serenity.md) and the Rust parts of [ADR 0003](0003-workspace-boundaries.md); completes [ADR 0040](0040-go-backend-migration.md).

## Context
Production switched to the Go backend on 2026-12-31 at 00:15 CET (G07). Rust has been stopped since, with its database, image, cold volume copies and final dumps kept as the rollback. Two builds in one repository cost double the CI time, keep a Rust toolchain and a patched vendored dependency alive, and let Go tests read Rust sources. The plan (G08) asks for one backend once the new one has run stably, has a verified backup and restore, and its expected cases no longer depend on the old build.

## Decision
- **Remove** the Rust application, crates, modules, vendored Serenity, spikes, toolchain and build files, `ci.yml`, the Rust `Dockerfile` and `compose.yaml`, and the Rust-only scripts, in one dedicated change. `compose.go.yaml` becomes `compose.yaml`; `.github/workflows/go.yml` is the only workflow and its aggregate job `go-required` is the single required check.
- **Keep** `apps/web`, `migrations/` and `sql/` (one SQL history that keeps the SQLx layout), `contracts/`, all ADRs and historical plans (amended, not rewritten), `scripts/backup.sh`, `restore.sh`, `verify-go-recovery.sh`, the cutover tool and its rehearsal, and Git history.
- **Replace the Rust reference with recorded results.** `contracts/parity/golden/<scenario>.json` holds the normalised results of the pinned reference (`v0.1.0-rc.6` plus a clock seam) for the 19 parity scenarios. `TestGoMatchesRecordedRustReference` replays them on Go. They are frozen: a change is a reviewed change of expected behavior, never a re-recording from Go. `contracts/frozen/` holds the Rust-derived lists (config keys, dynamic SQL ids, test ids) and `contracts/fixtures/sde` the static-data fixture.
- **Tag** the last commit that holds the Rust tree `rust-l02-final` before the removal merges, so the reference can be rebuilt.
- **Gate.** The change merges only when: one full day of observation and one successful run of each critical recurring workflow have passed; a fresh Go backup, isolated restore and Redis reconstruction have passed; `scripts/go-coverage.sh retire` exits 0 (every Rust test has a disposition); `go-required` has run green on `main`; the owner has set the retention window of the rollback artifacts and approves the change.
- **Never deleted by this decision:** the original Rust-era database, the Rust image digest, the cold copies and the final dumps. They have their own retention window set by the owner.

## Alternatives
- **Keep Rust in the repository, unbuilt.** Costs nothing in CI, but leaves stale code that nobody tests, a vendored patch and misleading rules. Git history and the tag keep the reference.
- **Keep the Rust parity job in CI indefinitely.** Needs a Rust toolchain and a 5-minute build for a reference that cannot change. The recorded results give the same expected cases.
- **Archive the Rust tree in a second repository.** Splits history for no benefit; a tag in this repository is enough.
- **Remove first, record results later.** The results can no longer be produced once the reference is gone, so recording happens first and is verified against Rust in the change that adds it.

## Trade-offs
The Rust reference cannot be run again without checking out the tag and a Rust toolchain. A golden file is a snapshot of the reference at one commit; it cannot show a Rust behavior no scenario exercised. Rust tests that were never ported (the disposition work behind the retire gate) are lost to day-to-day CI and survive only in Git history, so each one must be judged before the removal merges. Rollback to Rust after the removal means checking out the tag, building its image and restoring the Rust-era database; the fallback of ADR 0044 applies only while the original database is kept.

## Consequences
Contributors need only Go and Node. CI is one workflow. `AGENTS.md`, the README, the getting-started guide and the operations documents describe the Go backend only. The project-status entry for G08 records the Go release digest, the evidence and the completion decision when the gate holds, and L03 design opens from that point.

## Reconsider when
A parity question arises that a recorded result cannot answer, a Rust-only behavior is found missing in Go after the removal, or the owner wants the Rust fallback kept executable beyond the retention window.
