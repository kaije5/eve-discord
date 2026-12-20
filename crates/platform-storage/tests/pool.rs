#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::Arc;
use std::time::Duration;

use observability::PromText;
use platform_storage::{retry_transaction, Database, RetryReason, StorageConfig, StorageError};
use secrecy::{ExposeSecret, SecretString};
use sqlx::Row;

const INSERT_SCHEDULE: &str = "INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, next_run_at, updated_at) VALUES ($1, 'jobs:maintenance', 'T', 1, '{}', 1, 1)";

fn unreachable_config(password: &str) -> StorageConfig {
    // Port 1 refuses connections at once.
    let mut c = StorageConfig::new(SecretString::from(format!(
        "postgres://eve_user_x:{password}@127.0.0.1:1/eve_db_x"
    )));
    c.acquire_timeout = Duration::from_secs(2);
    c
}

#[tokio::test]
async fn debug_output_and_connect_errors_never_contain_the_password_or_host() {
    let config = unreachable_config("hunter2-secret");
    assert!(!format!("{config:?}").contains("hunter2-secret"));
    let error = Database::connect(&config).await.unwrap_err();
    let text = format!("{error} {error:?}");
    for leaked in ["hunter2-secret", "127.0.0.1", "eve_user_x", "eve_db_x"] {
        assert!(!text.contains(leaked), "error leaked {leaked}: {text}");
    }
    assert!(matches!(error, StorageError::Open(_)));
}

#[tokio::test]
async fn an_unparseable_url_is_reported_without_echoing_it() {
    let config = StorageConfig::new(SecretString::from("not a url hunter2-secret"));
    let error = Database::connect(&config).await.unwrap_err();
    assert!(!format!("{error}").contains("hunter2-secret"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_wrong_password_or_database_is_reported_without_naming_either() {
    let t = common::migrated().await;
    let url = t.url();
    let url = url.expose_secret();
    let (scheme_user, rest) = url.split_once('@').unwrap();
    let user = scheme_user
        .trim_start_matches("postgres://")
        .split(':')
        .next()
        .unwrap();
    let bad_password = format!("postgres://{user}:wrong-pw-xyz@{rest}");
    let error = Database::connect(&StorageConfig::new(SecretString::from(bad_password)))
        .await
        .unwrap_err();
    let text = error.to_string();
    assert!(
        !text.contains("wrong-pw-xyz") && !text.contains(user),
        "{text}"
    );
    let missing_db = url.rsplit_once('/').unwrap().0.to_owned() + "/no_such_database_zz";
    let error = Database::connect(&StorageConfig::new(SecretString::from(missing_db)))
        .await
        .unwrap_err();
    assert!(
        !error.to_string().contains("no_such_database_zz"),
        "{error}"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn connect_applies_the_configured_server_side_timeouts() {
    let t = common::migrated().await;
    let mut config = t.config();
    config.statement_timeout = Duration::from_millis(1500);
    config.lock_timeout = Duration::from_millis(700);
    config.idle_in_transaction_timeout = Duration::from_millis(9000);
    let db = Database::connect(&config).await.unwrap();
    for (setting, expected) in [
        ("statement_timeout", "1500ms"),
        ("lock_timeout", "700ms"),
        ("idle_in_transaction_session_timeout", "9s"),
        ("application_name", "eve-companion"),
    ] {
        let value: String = sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SHOW {setting}")))
            .fetch_one(db.pool())
            .await
            .unwrap();
        assert_eq!(value, expected, "{setting}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_runaway_statement_is_cancelled_by_the_server() {
    let t = common::migrated().await;
    let mut config = t.config();
    config.statement_timeout = Duration::from_millis(300);
    let db = Database::connect(&config).await.unwrap();
    let error = sqlx::query("SELECT pg_sleep(5)")
        .execute(db.pool())
        .await
        .map_err(StorageError::from)
        .unwrap_err();
    assert_eq!(error, StorageError::Query("statement timed out".into()));
    assert_eq!(error.category(), kernel::ErrorCategory::TransientInfra);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn foreign_keys_are_always_enforced() {
    let t = common::migrated().await;
    let result = sqlx::query(
        "INSERT INTO monitoring_bucket_series (bucket_start, series, last_status, worst_status, outcomes) \
         VALUES (1, 's', 'healthy', 'healthy', '{}')",
    )
    .execute(t.db.pool())
    .await;
    assert!(result.is_err());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_unique_violation_is_a_conflict_and_carries_no_values() {
    let t = common::migrated().await;
    sqlx::query(INSERT_SCHEDULE)
        .bind("dup")
        .execute(t.db.pool())
        .await
        .unwrap();
    let error: StorageError = sqlx::query(INSERT_SCHEDULE)
        .bind("dup")
        .execute(t.db.pool())
        .await
        .unwrap_err()
        .into();
    assert_eq!(error, StorageError::Conflict);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn ping_fails_before_migration_and_passes_after() {
    let t = platform_storage::testing::TestDb::empty().await;
    assert!(t.db.ping().await.is_err());
    t.db.migrate().await.unwrap();
    t.db.migrate().await.unwrap();
    t.db.ping().await.unwrap();
}

async fn run_sql(t: &common::TestDb, sql: &str) {
    sqlx::query(sqlx::AssertSqlSafe(sql.to_owned()))
        .execute(t.db.pool())
        .await
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn ping_rejects_a_history_that_is_not_the_one_this_build_expects() {
    // A migration this build does not know: the database is newer than the binary.
    let t = common::migrated().await;
    run_sql(
        &t,
        "INSERT INTO _sqlx_migrations (version, description, success, checksum, execution_time) \
         VALUES (9999, 'future', true, '\\x00', 0)",
    )
    .await;
    let error = t.db.ping().await.unwrap_err();
    assert!(error.to_string().contains("9999"), "{error}");

    // A changed migration file.
    let t = common::migrated().await;
    run_sql(
        &t,
        "UPDATE _sqlx_migrations SET checksum = '\\x00' WHERE version = 1",
    )
    .await;
    assert!(t.db.ping().await.is_err());

    // A half-applied migration.
    let t = common::migrated().await;
    run_sql(
        &t,
        "UPDATE _sqlx_migrations SET success = false WHERE version = 1",
    )
    .await;
    assert!(t.db.ping().await.is_err());

    // A migration this build ships but the database lacks.
    let t = common::migrated().await;
    run_sql(&t, "TRUNCATE _sqlx_migrations").await;
    assert!(t.db.ping().await.is_err());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn begin_records_the_time_to_check_out_a_connection() {
    let t = common::migrated().await;
    let before = t.db.acquire_wait().count();
    t.db.begin().await.unwrap().commit().await.unwrap();
    assert_eq!(t.db.acquire_wait().count(), before + 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_pool_with_every_connection_busy_times_out_instead_of_waiting_forever() {
    let t = common::migrated().await;
    let mut config = t.config();
    config.max_connections = 1;
    // The timeout also bounds the first connection, which a busy test server can delay by
    // hundreds of milliseconds, so it is generous; the point is that the wait ends.
    config.acquire_timeout = Duration::from_secs(2);
    let db = Database::connect(&config).await.unwrap();
    let _held = db.begin().await.unwrap();
    let started = std::time::Instant::now();
    let error = db.begin().await.unwrap_err();
    assert!(started.elapsed() < Duration::from_secs(10));
    assert_eq!(
        error.category(),
        kernel::ErrorCategory::TransientInfra,
        "{error}"
    );
}

/// Locks `key`'s row in a transaction on `db` and returns the open transaction.
async fn lock_row(db: &Database, key: &str) -> platform_storage::Tx<'static> {
    let mut tx = db.begin().await.unwrap();
    sqlx::query("SELECT 1 FROM scheduled_jobs WHERE schedule_key = $1 FOR UPDATE")
        .bind(key)
        .fetch_one(&mut *tx)
        .await
        .unwrap();
    tx
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_lock_wait_that_runs_out_is_retryable_and_leaves_nothing_behind() {
    let t = common::migrated().await;
    for key in ["a", "b"] {
        sqlx::query(INSERT_SCHEDULE)
            .bind(key)
            .execute(t.db.pool())
            .await
            .unwrap();
    }
    let mut config = t.config();
    config.lock_timeout = Duration::from_millis(250);
    let waiter = Database::connect(&config).await.unwrap();

    let holder = lock_row(&t.db, "a").await;
    let mut tx = waiter.begin().await.unwrap();
    sqlx::query("UPDATE scheduled_jobs SET updated_at = 2 WHERE schedule_key = 'b'")
        .execute(&mut *tx)
        .await
        .unwrap();
    let error: StorageError =
        sqlx::query("UPDATE scheduled_jobs SET updated_at = 2 WHERE schedule_key = 'a'")
            .execute(&mut *tx)
            .await
            .unwrap_err()
            .into();
    assert_eq!(error, StorageError::Retryable(RetryReason::LockTimeout));
    assert!(error.is_retryable());
    tx.rollback().await.unwrap();
    holder.rollback().await.unwrap();
    let updated: i64 =
        sqlx::query_scalar("SELECT count(*) FROM scheduled_jobs WHERE updated_at = 2")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
    assert_eq!(
        updated, 0,
        "the timed-out transaction must not leave its first write"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_deadlock_victim_is_retryable_and_the_retry_succeeds() {
    let t = common::migrated().await;
    for key in ["a", "b"] {
        sqlx::query(INSERT_SCHEDULE)
            .bind(key)
            .execute(t.db.pool())
            .await
            .unwrap();
    }
    let barrier = Arc::new(tokio::sync::Barrier::new(2));
    let runs = Arc::new(AtomicU32::new(0));
    let mut tasks = Vec::new();
    for (first, second) in [("a", "b"), ("b", "a")] {
        let db = t.another().await;
        let barrier = barrier.clone();
        let runs = runs.clone();
        tasks.push(tokio::spawn(async move {
            let db2 = db.clone();
            let own_runs = Arc::new(AtomicU32::new(0));
            let out = retry_transaction(&db, 5, || {
                let db = db2.clone();
                let barrier = barrier.clone();
                let runs = runs.clone();
                let own_runs = own_runs.clone();
                async move {
                    runs.fetch_add(1, Ordering::SeqCst);
                    let own = own_runs.fetch_add(1, Ordering::SeqCst);
                    let mut tx = db.begin().await?;
                    sqlx::query(
                        "UPDATE scheduled_jobs SET updated_at = updated_at + 1 WHERE schedule_key = $1",
                    )
                    .bind(first)
                    .execute(&mut *tx)
                    .await?;
                    if own == 0 {
                        // Both sides hold their first lock before asking for the second.
                        barrier.wait().await;
                    }
                    sqlx::query(
                        "UPDATE scheduled_jobs SET updated_at = updated_at + 1 WHERE schedule_key = $1",
                    )
                    .bind(second)
                    .execute(&mut *tx)
                    .await?;
                    tx.commit().await?;
                    Ok::<_, StorageError>(())
                }
            })
            .await;
            (db, out)
        }));
    }
    let mut retried = 0;
    for task in tasks {
        let (db, out) = task.await.unwrap();
        out.unwrap();
        let mut text = PromText::new();
        db.render_metrics(&mut text).await;
        retried += u64::from(text.finish().contains("db_transaction_retries_total 1"));
    }
    assert_eq!(retried, 1, "exactly one side lost the deadlock and retried");
    assert_eq!(runs.load(Ordering::SeqCst), 3);
    let total: i64 = sqlx::query_scalar("SELECT sum(updated_at)::bigint FROM scheduled_jobs")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    // Two rows start at 1; each of the two transactions adds 1 to both exactly once.
    assert_eq!(total, 2 + 4, "every update was applied exactly once");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn serializable_transactions_that_conflict_fail_retryably() {
    let t = common::migrated().await;
    let other = t.another().await;
    let mut a = t.db.begin_serializable().await.unwrap();
    let mut b = other.begin_serializable().await.unwrap();
    for tx in [&mut a, &mut b] {
        sqlx::query("SELECT count(*) FROM scheduled_jobs")
            .fetch_one(&mut **tx)
            .await
            .unwrap();
    }
    sqlx::query(INSERT_SCHEDULE)
        .bind("x")
        .execute(&mut *a)
        .await
        .unwrap();
    sqlx::query(INSERT_SCHEDULE)
        .bind("y")
        .execute(&mut *b)
        .await
        .unwrap();
    a.commit().await.unwrap();
    let error: StorageError = b.commit().await.unwrap_err().into();
    assert_eq!(
        error,
        StorageError::Retryable(RetryReason::SerializationFailure)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn retry_transaction_stops_at_the_limit_and_never_retries_a_permanent_error() {
    let t = common::migrated().await;
    let runs = AtomicU32::new(0);
    let out: Result<(), _> = retry_transaction(&t.db, 3, || {
        runs.fetch_add(1, Ordering::SeqCst);
        async { Err(StorageError::Retryable(RetryReason::Deadlock)) }
    })
    .await;
    assert_eq!(out, Err(StorageError::Retryable(RetryReason::Deadlock)));
    assert_eq!(runs.load(Ordering::SeqCst), 3);

    runs.store(0, Ordering::SeqCst);
    let out: Result<(), _> = retry_transaction(&t.db, 3, || {
        runs.fetch_add(1, Ordering::SeqCst);
        async { Err(StorageError::Conflict) }
    })
    .await;
    assert_eq!(out, Err(StorageError::Conflict));
    assert_eq!(runs.load(Ordering::SeqCst), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn lock_waiters_and_pool_state_are_visible_to_monitoring() {
    let t = common::migrated().await;
    sqlx::query(INSERT_SCHEDULE)
        .bind("a")
        .execute(t.db.pool())
        .await
        .unwrap();
    let holder = lock_row(&t.db, "a").await;
    let other = t.another().await;
    let waiting = tokio::spawn(async move {
        let mut tx = other.begin().await.unwrap();
        sqlx::query("SELECT 1 FROM scheduled_jobs WHERE schedule_key = 'a' FOR UPDATE")
            .fetch_one(&mut *tx)
            .await
            .map(|_| ())
    });
    // The waiter appears in the server's view of lock waits.
    let mut seen = 0;
    for _ in 0..100 {
        seen = t.db.lock_stats().await.unwrap().waiting;
        if seen > 0 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    assert_eq!(seen, 1);
    holder.rollback().await.unwrap();
    waiting.await.unwrap().unwrap();

    let mut text = PromText::new();
    t.db.render_metrics(&mut text).await;
    let text = text.finish();
    for name in [
        "db_pool_connections{state=\"idle\"}",
        "db_pool_connections{state=\"in_use\"}",
        "db_pool_max_connections 8",
        "db_acquire_duration_seconds_count",
        "db_transaction_rollbacks_total{cause=\"deadlock\"} 0",
        "db_transaction_retries_total 0",
        "db_lock_waiting_sessions",
        "db_deadlocks_total",
    ] {
        assert!(text.contains(name), "missing {name} in:\n{text}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn every_test_database_is_private() {
    let a = common::migrated().await;
    let b = common::migrated().await;
    sqlx::query(INSERT_SCHEDULE)
        .bind("only-in-a")
        .execute(a.db.pool())
        .await
        .unwrap();
    let n: i64 = sqlx::query("SELECT count(*) FROM scheduled_jobs")
        .fetch_one(b.db.pool())
        .await
        .unwrap()
        .get(0);
    assert_eq!(n, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn metrics_render_without_waiting_for_a_busy_pool() {
    let t = common::TestDb::empty().await;
    let mut config = t.config();
    config.max_connections = 1;
    config.acquire_timeout = std::time::Duration::from_secs(30);
    let db = platform_storage::Database::connect(&config).await.unwrap();
    // Hold the only connection: the lock statistics cannot run.
    let _held = db.pool().acquire().await.unwrap();
    let mut out = PromText::new();
    let started = std::time::Instant::now();
    db.render_metrics(&mut out).await;
    assert!(
        started.elapsed() < std::time::Duration::from_secs(5),
        "scrape waited for the pool"
    );
    assert!(out.finish().contains("db_pool_max_connections"));
}
