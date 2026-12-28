# Migration contracts

Versioned behavioral evidence for the [Go migration](../docs/superpowers/plans/2026-12-28-go-migration.md) ([ADR 0040](../docs/adr/0040-go-backend-migration.md)).

- `coverage.csv` maps every Rust test at the L02 reference (`id` = `path::function`) to its Go replacement.
- Columns: `id`, `owner` (module or platform crate), `fixture`, `expected` (result and side effects), `go_test`, `status`, `evidence`, `rationale`.
- Status: `unported`, `passed`, `approved-reset`, `blocked`, `failed`, `live-pending`, `removed`.
- `removed` and `approved-reset` need a `rationale`. Group equivalent Rust tests only by naming the group in `rationale`.
- `bash scripts/go-coverage.sh check` runs in CI. It fails on a Rust test with no row, a row whose test vanished and is not `removed`, an unknown status, or a removal without a rationale.
- `bash scripts/go-coverage.sh list` prints the current Rust test IDs. `init` creates the table once.
- `capabilities.md` lists non-test capabilities (flags, CLI, schedules, routes, erasure) that need scenarios. Not covered by the check yet.
- `deployed-baseline.md` records the observed production release, schema and flags (G00.1).
- Fixtures contain no secrets, real characters or database dumps.

Limit: the scanner finds `#[test]`, `#[tokio::test]`, `#[sqlx::test]`, `#[rstest]` and `proptest!` functions. Web tests (`apps/web`) are kept, not ported.
