//! Isolated PostgreSQL databases for tests. Enabled by the `testing` feature; add it to
//! `[dev-dependencies]` only.
//!
//! Set `TEST_POSTGRES_URL` to a throwaway server (a role that may `CREATE DATABASE`). Every
//! [`TestDb`] creates its own database, so tests run in parallel without sharing rows or
//! sequences, and drops it when the value goes out of scope, also after a failed assertion.
//! Tests that use it carry `#[ignore]`, so a plain `cargo test` does not claim a run it did not
//! make; run them with `cargo test -- --include-ignored`.
//!
//! ```ignore
//! #[tokio::test]
//! #[ignore = "needs TEST_POSTGRES_URL"]
//! async fn works() {
//!     let t = platform_storage::testing::TestDb::migrated().await;
//!     sqlx::query("SELECT 1").execute(t.db.pool()).await.unwrap();
//! }
//! ```

// Test support only: a failed setup must abort the test loudly, so `expect` is intended here.
#![allow(clippy::expect_used, clippy::unwrap_used)]

use secrecy::{ExposeSecret, SecretString};
use sqlx::{Connection, PgConnection};

use crate::{Database, StorageConfig};

/// Name of the environment variable that holds the server URL.
pub const URL_VAR: &str = "TEST_POSTGRES_URL";

/// A private database on the test server, with a pool open on it.
#[derive(Debug)]
pub struct TestDb {
    pub db: Database,
    admin_url: SecretString,
    url: SecretString,
    name: String,
}

impl TestDb {
    /// A database with the shared migration history applied.
    ///
    /// # Panics
    /// When `TEST_POSTGRES_URL` is unset or the server cannot be reached. A test that needs the
    /// service must fail loudly rather than pass without running.
    pub async fn migrated() -> TestDb {
        let t = Self::empty().await;
        t.db.migrate()
            .await
            .expect("apply migrations to test database");
        t
    }

    /// A database with no tables at all, for tests of the migration itself.
    ///
    /// # Panics
    /// As [`TestDb::migrated`].
    pub async fn empty() -> TestDb {
        let admin_url = std::env::var(URL_VAR)
            .unwrap_or_else(|_| panic!("{URL_VAR} must point at a disposable PostgreSQL server"));
        let name = format!("eve_test_{}", uuid::Uuid::new_v4().simple());
        let mut admin = PgConnection::connect(&admin_url)
            .await
            .expect("connect to the test server");
        sqlx::query(sqlx::AssertSqlSafe(format!("CREATE DATABASE \"{name}\"")))
            .execute(&mut admin)
            .await
            .expect("create the test database");
        let _ = admin.close().await;
        let url = with_database(&admin_url, &name);
        let db = Database::connect(&Self::config_for(&url))
            .await
            .expect("connect to the test database");
        TestDb {
            db,
            admin_url: SecretString::from(admin_url),
            url,
            name,
        }
    }

    fn config_for(url: &SecretString) -> StorageConfig {
        let mut config = StorageConfig::new(url.clone());
        config.max_connections = 8;
        config
    }

    /// Settings that reach this database, for code that builds its own pool or for a second
    /// `Database` that plays another process.
    #[must_use]
    pub fn config(&self) -> StorageConfig {
        Self::config_for(&self.url)
    }

    /// The connection URL of this database.
    #[must_use]
    pub fn url(&self) -> SecretString {
        self.url.clone()
    }

    /// An independent pool on the same database: a second claimant, scheduler or process.
    ///
    /// # Panics
    /// When the database cannot be reached.
    pub async fn another(&self) -> Database {
        Database::connect(&self.config())
            .await
            .expect("second pool on the test database")
    }
}

impl Drop for TestDb {
    fn drop(&mut self) {
        let admin_url = self.admin_url.expose_secret().to_owned();
        let name = self.name.clone();
        // `Drop` cannot await, and the test's runtime may be shutting down: use a thread with a
        // runtime of its own. FORCE ends sessions that a failed test left open.
        let _ = std::thread::spawn(move || {
            let Ok(rt) = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
            else {
                return;
            };
            rt.block_on(async move {
                if let Ok(mut admin) = PgConnection::connect(&admin_url).await {
                    let _ = sqlx::query(sqlx::AssertSqlSafe(format!(
                        "DROP DATABASE IF EXISTS \"{name}\" WITH (FORCE)"
                    )))
                    .execute(&mut admin)
                    .await;
                    let _ = admin.close().await;
                }
            });
        })
        .join();
    }
}

/// `url` with its database replaced by `name`. A URL is `scheme://user:pass@host:port/db?query`.
fn with_database(url: &str, name: &str) -> SecretString {
    let (head, query) = url
        .split_once('?')
        .map_or((url, None), |(h, q)| (h, Some(q)));
    let authority_end = head.find("://").map_or(0, |i| i + 3);
    let base = match head[authority_end..].find('/') {
        Some(i) => &head[..authority_end + i],
        None => head,
    };
    let mut out = format!("{base}/{name}");
    if let Some(q) = query {
        out.push('?');
        out.push_str(q);
    }
    SecretString::from(out)
}
