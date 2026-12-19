#!/usr/bin/env bash
# Runs every test of the workspace, including the PostgreSQL and Redis tests that are #[ignore]d so
# that a plain `cargo test` never claims a run it did not make. Needs disposable services:
#
#   TEST_POSTGRES_URL=postgres://postgres:...@127.0.0.1:5432/postgres   (a role that may CREATE DATABASE)
#   REDIS_URL=redis://127.0.0.1:6379
#
# Every test makes and drops its own database, but Redis keys carry a per-test prefix: use a
# server that holds nothing you need. The server should allow some 300 connections
# (`postgres -c max_connections=300`); see docs/development/testing.md.
# The server must also load `pg_stat_statements` and keep every entry, because the run ends by
# checking that each SQL statement built at run time was executed during it
# (crates/platform-storage/tests/checked_sql.rs): `postgres -c max_connections=300
# -c shared_preload_libraries=pg_stat_statements -c pg_stat_statements.max=200000
# -c pg_stat_statements.track_utility=off`.
# Never run this against production services. Live tests (Discord, ESI, SSO) and the load
# measurements are opt-in and stay out of it.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${TEST_POSTGRES_URL:?set TEST_POSTGRES_URL to a disposable PostgreSQL server}"
: "${REDIS_URL:?set REDIS_URL to a disposable Redis server}"

# Clear the server's statement statistics, so the final check sees only this run.
DYNAMIC_SQL_STATS=reset cargo test -p platform-storage --test checked_sql dynamic_statements_ran_in_the_suite \
  -- --include-ignored

# platform-eve holds the live-network tests; its offline tests do not need --include-ignored.
cargo test --workspace --all-features --exclude platform-eve --no-fail-fast -- --include-ignored \
  --skip the_test_bot_token_is_accepted_by_discord \
  --skip dynamic_statements_ran_in_the_suite \
  --skip population_collects_evaluates_delivers_and_reports_sizes \
  --skip sampler_alone_does_not_grow_memory_and_its_history_stays_small
cargo test -p platform-eve --all-features

# Every runtime-built statement must have been executed by the run above.
cargo test -p platform-storage --test checked_sql dynamic_statements_ran_in_the_suite -- --include-ignored
