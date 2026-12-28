# ADR 0033 — PostgreSQL and compile-time SQL checks

## Status
Accepted for the [post-P05 milestone](../product/expansion-roadmap.md). Supersedes
[ADR 0004](0004-sqlite-source-of-truth.md) at cutover and amends the storage
portion of [ADR 0016](0016-deployment-topology.md). SQLite remained authoritative
until the migration passed verification; production cut over on 2026-12-20
([project status](../project-status.md#postgresql-cutover-2026-12-20)).

Carried into the Go backend by [ADR 0040](0040-go-backend-migration.md): one migration history, immutable applied SQL and checked SQL apply to both backends.

## Context
The SQLite market drill met its target. It did not exercise concurrent stock
reservations, contracts and transport. The owner selected PostgreSQL before P06
so these modules and future work share one schema and query validation process.

## Decision
Use PostgreSQL via SQLx with a single migration history for the new engine.
Preserve the applied SQLite history for source verification and rollback.
Keep integer hundredths and UTC epoch timestamps. Compile eligible literal SQL
against the migrated database and check offline metadata in CI. Exercise dynamic
statements in integration tests. Keep database types inside adapters.

Protect read-modify-write operations explicitly. Lock a stable parent before
reading dependent rows, including when a reservation does not yet exist.
Use consistent lock order, conditional updates and unique idempotency keys.
Keep the outbox in the same transaction. Retry only complete, replay-safe
transactions on serialization failure or deadlock. Never repeat external effects.

## Amendment: how the SQL is checked (assignment 6)
The decision said to compile eligible literal SQL against the migrated database and keep offline
metadata. The code has some 460 SQL call sites, almost all `sqlx::query(...).bind(...)` chains
written for the SQLite engine and ported to PostgreSQL by three owners in parallel. Rewriting them
as `query!` macros changes row types and nullability at every site and cannot be reviewed as a
port, so it was not done. The check that was built keeps the property the decision wanted (a wrong
table, column, placeholder count or type fails before release) with a different mechanism:

- `crates/platform-storage/tests/checked_sql.rs` parses every production source file with `syn`,
  collects each string literal passed to `sqlx::query`, `query_as` or `query_scalar`, and prepares
  it on a fresh connection to a freshly migrated database. A statement the server rejects fails the
  test and names the file and function.
- The shape of each statement (parameter types, column names and types) is committed in
  `sql/checked-queries.json`. A schema change that alters a statement shows up as a diff of that
  file, which is the offline metadata of this design. CI compares it with what the migrated
  database reports; `UPDATE_SQL_MANIFEST=1` regenerates it.
- Statements assembled at run time (`format!` of fixed fragments, `concat!`, a macro, or one of a
  fixed set chosen by a `match` or array) cannot be read from the source. Each is listed in the
  test with the integration test that runs it, and a new unlisted one fails the check. Fixed
  literals chosen at run time are also prepared. No statement is built from user input.
- A name in that list proves nothing about what ran, so each entry also names the statement text
  the server must have executed. `scripts/test-integration.sh` clears `pg_stat_statements` before
  the whole suite and fails afterwards when a listed statement was not executed, or when the server
  evicted entries (then an absence proves nothing). A covering test that is deleted, compiled out,
  commented out or no longer calls its function therefore fails the run. The disposable server
  needs `shared_preload_libraries=pg_stat_statements` and a large `pg_stat_statements.max`.
- No `query!` macro exists, so no build step reads a database: `SQLX_OFFLINE=true` is set in CI and
  the Dockerfile and the release build is offline and locked.

Not covered: Rust types of bound values and decoded columns (a `String` read from a `bigint` fails
at run time, in the integration tests), and the SQLite statements of the transfer tool and
`platform-storage/src/backup.rs`, which read the migration source.

Reconsider the macros when the SQLite code is gone and the ports have settled: the manifest then
lists the statements to convert, a module at a time.

## Alternatives
SQLite with checked queries costs less to operate and retains a single writer.
Diesel adds a repository rewrite. Supporting both engines permanently doubles
the concurrency and migration test matrix.

## Trade-offs
PostgreSQL permits independent writes but requires a private service, secret
management, connection limits, backups and contention monitoring. No throughput
improvement is assumed.

## Consequences
Run automated regressions on both engines. Stop writers and workers, take and verify
a consistent SQLite backup, then import into an empty PostgreSQL database.
Preserve IDs, encrypted grants and completion guards, advance identity sequences
past historical high-water marks and compare rows and ownership before enabling
writes. Test restore and Redis reconstruction. Before reopening writes, rollback
uses the previous binary and frozen SQLite backup. After reopening, stop writes
and reconcile subsequent changes before reverting. Never silently discard them.

## Reconsider when
Measured contention, recovery time or host resource costs exceed deployment
targets, or the deployment topology changes.
