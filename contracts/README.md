# Migration contracts

Versioned behavioral evidence for the [Go migration](../docs/superpowers/plans/2026-12-28-go-migration.md) ([ADR 0040](../docs/adr/0040-go-backend-migration.md)).

- `coverage.csv` maps every Rust test at the L02 reference (`id` = `path::function`) to its Go replacement.
- Columns: `id`, `owner` (module or platform crate), `fixture`, `expected` (result and side effects), `go_test`, `status`, `evidence`, `rationale`.
- Status: `unported`, `passed`, `approved-reset`, `blocked`, `failed`, `live-pending`, `removed`.
- `removed` and `approved-reset` need a `rationale`. Group equivalent Rust tests only by naming the group in `rationale`.
- `bash scripts/go-coverage.sh check` runs in CI. It fails on a Rust test with no row, a row whose test vanished and is not `removed`, an unknown status, or a removal without a rationale.
- `bash scripts/go-coverage.sh list` prints the current Rust test IDs. `init` creates the table once.
- `capabilities.md` lists non-test capabilities (flags, CLI, schedules, routes, erasure) that need scenarios.
- `cases/` holds shared behavior cases (strict JSON). A Rust runner and a Go runner read the same file: money, inventory availability and reservations, Today, market quote, finance settlement and wallet scenarios (`cases/finance-settlement`, `cases/finance-wallet`), colonies (forecast, reminder state, pickup bound), contracts (`cases/contracts-rules`, `cases/contracts-appraisal`) and market depth ladders (`cases/market-depth`), HTTP examples, and a comparison scenario.
- `http/` holds the route inventory (`routes.csv`) and the OpenAPI 3.1 description. `messages/` holds the job envelope, payload schemas, examples and registry.
- Run the contract checks with `cd backend && go test -race -count=1 ./...` (no Rust needed). The Rust side: `cargo test -p contract-reference` (PostgreSQL cases need `TEST_POSTGRES_URL` and `-- --include-ignored`), `cargo test -p accounts contract_tests -- --include-ignored`, `cargo test -p companion --test job_contracts`.
- To change a contract: edit the file, run both sides, update every consumer. A change that skips one side fails there.
- `sql/sqlx-migrations.json` holds the `_sqlx_migrations` rows the real Rust SQLx migrator wrote for `migrations/postgres` (version, description, success, SHA-384). The Go runner and its manifest are tested against it (G02.2); it may not change for an applied migration.
- `sql/go-statements.json` is the manifest of the Go statements (text hash, parameter and result types); `sql/rust-statements.csv` maps each of the 523 literal and 22 runtime-built Rust statements to a Go statement, an unported module or a retirement (G02.3).
- `deployed-baseline.md` records the observed production release, schema and flags (G00.1).
- `parity/` is the G06 parity harness input: the synthetic `snapshot.sql`, per-scenario `fragments/`, `scenarios/*.json` (with the routes each covers; a route that never existed in the Rust reference is listed as Go-only in `backend/internal/parity/guard_test.go` instead, with the Go test that proves it), the reviewed `normalise.json` (the only fields the comparison ignores), `known-gaps.json` (empty since G06.7G, kept empty by a test), and `rust/` (the clock seam and control server for the pinned Rust reference). Run: [testing](../docs/development/testing.md#parity-harness-g06).
- Fixtures contain no secrets, real characters or database dumps.

Limit: the scanner finds `#[test]`, `#[tokio::test]`, `#[sqlx::test]`, `#[rstest]` and `proptest!` functions. Web tests (`apps/web`) are kept, not ported.

## Retirement inputs (G08)

`frozen/` holds the Rust-derived lists the Go tests compare against (config keys, dynamic SQL ids, test ids), so they run without the Rust sources. `fixtures/sde/` is the static-data fixture the Go tests read. `parity/golden/` holds the recorded result of the pinned Rust reference for each scenario in `parity/scenarios/`. See [G08 retirement gate](../docs/development/g08-retirement.md).
