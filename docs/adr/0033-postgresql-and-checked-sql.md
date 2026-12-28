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

## Amendment: the Go statement layer (G02.3)

The Go backend ([ADR 0040](0040-go-backend-migration.md)) keeps the same property with a stricter
mechanism, because it has no legacy call sites to port in bulk. The rules live in
`internal/platform/pg` and `internal/platform/sqlcheck`:

- **One way to run SQL.** A statement is declared once with literal text, `pg.Static(name, sql)` or
  `pg.NewFamily(name, pg.Variant{Key, SQL}...)` for the few statements whose shape varies, and run
  through a `Pool` or transaction by its `pg.Stmt`. No function takes SQL text at run time, so a
  statement cannot be built from input. A family variant is chosen by a declared key; an unknown
  key is a defect.
- **Source scan.** `sqlcheck.Scan` parses the production sources and fails on a non-literal
  declaration, on SQL text outside a declaration, on a driver import (`pgx`, `database/sql`)
  outside `pg`, `pgerr`, `migrate` and `pgtest`, and on a test helper imported by production code.
  Fixtures break each rule to show it fails.
- **Prepared against a migrated database.** `sqlcheck.Build` prepares every production statement and
  variant on a freshly migrated database and records the hash of its text and the parameter and
  result types the server reports. `contracts/sql/go-statements.json` holds them;
  `UPDATE_SQL_MANIFEST=1 go test ./internal/app -run Manifest` regenerates the file, and the diff
  is the review.
- **Binding and decoding are exercised.** Each statement is run by a test with real values
  (`stmt_test.go` covers every wire type used: integers, text, booleans, timestamps, bytea,
  numeric as text, jsonb and arrays, and NULL into pointers). The run counter on every statement and
  variant is the execution evidence: a package that declares statements uses `sqlcheck.Main` as its
  `TestMain`, which fails the run when a statement or variant it declares never ran. The evidence is
  not judged without a database (a skipped local run) or with a `-run` filter; in CI the database
  tests fail instead of skipping, so the check always applies there.
- **Every Rust statement has a disposition.** `contracts/sql/rust-statements.csv` lists the 523
  literal statements of `sql/checked-queries.json` and the 22 runtime-built ones of
  `checked_sql.rs`. Each is mapped to a Go statement, to the module that will port it, or to a
  documented retirement; a Go statement that no row accounts for fails the check. Ports update
  their rows in the same change.

Not covered: the migration runner's own few statements (the SQLx protocol, tested against the rows
the real SQLx migrator wrote), and Go types of bound values beyond what the tests exercise.

## Amendment: transactions and the outbox (G02.4)

`pg.Pool.InTx` is the only way to open a transaction. The rules it enforces, each with a test:

- **Bounded pool.** `DATABASE__MAX_CONNECTIONS` connections, an acquire timeout and server-side
  statement, lock and idle-in-transaction timeouts on every connection (G02.1).
- **Replay-safe retries.** Only serialization failure (`40001`), deadlock (`40P01`) and lock
  timeout (`55P03`) are retried, at most `MaxAttempts` times (default 3) with back-off; the whole
  function runs again in a new transaction, so it must not leave effects outside the database.
  Any other error, a cancelled context or a panic rolls back and is returned.
- **Lock order.** `Tx.LockAll` takes advisory locks on the sorted, de-duplicated keys (`pg.KeyOf`
  derives a key from its parts), so transactions needing the same set queue instead of
  deadlocking. A test holds the lowest key and proves the waiter holds no other lock.
- **Guarded updates.** `Tx.ExecExpect` rolls the transaction back unless exactly the expected
  number of rows changed. The outbox's claim operations change a row only while the claim's lease
  is still the row's lease.
- **No network inside a transaction.** The context handed to the function is marked
  (`internal/platform/txguard`); the Redis adapter refuses every command on a marked context with
  `ErrInTransaction`. A new network adapter must call `txguard.Refuse` in its hook.
- **Domain write and event are one commit.** `pgstore.Enqueue` accepts the caller's transaction
  and is idempotent per (queue, idempotency key). Tests show the business row and its event commit
  together, that an outbox insert failing after the business write (a taken event id) rolls both
  back, that an error after the enqueue removes the event too, and that a retried transaction
  leaves exactly one event.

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
