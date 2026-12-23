//! Snooze storage. A row binds an item key to the evidence fingerprint it was snoozed at.

use futures_util::future::BoxFuture;
use kernel::{
    ErrorCategory, PortError, TodayError, UnixMillis, WorkspaceDataEraser, WorkspaceId,
};
use platform_storage::Database;

pub trait SnoozeStore: Send + Sync {
    /// `(item key, evidence)` of every snooze of the workspace.
    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<(String, String)>, TodayError>>;
    /// Inserts or replaces the snooze of `key`.
    fn put<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
        evidence: &'a str,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), TodayError>>;
    /// Removes the named snoozes and returns how many existed.
    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        keys: &'a [String],
    ) -> BoxFuture<'a, Result<u64, TodayError>>;
}

#[derive(Clone)]
pub struct PgSnoozeStore {
    db: Database,
}

impl PgSnoozeStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }
}

fn storage(error: &sqlx::Error) -> TodayError {
    tracing::warn!(error = %error, "today storage failure");
    TodayError::Unavailable
}

impl SnoozeStore for PgSnoozeStore {
    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<(String, String)>, TodayError>> {
        Box::pin(async move {
            sqlx::query_as(
                "SELECT item_key, evidence FROM today_snoozes WHERE workspace_id = $1 ORDER BY item_key",
            )
            .bind(w.as_str())
            .fetch_all(self.db.pool())
            .await
            .map_err(|e| storage(&e))
        })
    }

    fn put<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
        evidence: &'a str,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            sqlx::query(
                "INSERT INTO today_snoozes (workspace_id, item_key, evidence, snoozed_at)
                 VALUES ($1, $2, $3, $4)
                 ON CONFLICT (workspace_id, item_key)
                 DO UPDATE SET evidence = EXCLUDED.evidence, snoozed_at = EXCLUDED.snoozed_at",
            )
            .bind(w.as_str())
            .bind(key)
            .bind(evidence)
            .bind(now.as_i64())
            .execute(self.db.pool())
            .await
            .map(|_| ())
            .map_err(|e| storage(&e))
        })
    }

    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        keys: &'a [String],
    ) -> BoxFuture<'a, Result<u64, TodayError>> {
        Box::pin(async move {
            if keys.is_empty() {
                return Ok(0);
            }
            sqlx::query(
                "DELETE FROM today_snoozes WHERE workspace_id = $1 AND item_key = ANY($2)",
            )
            .bind(w.as_str())
            .bind(keys)
            .execute(self.db.pool())
            .await
            .map(|r| r.rows_affected())
            .map_err(|e| storage(&e))
        })
    }
}

/// Removes a workspace's snoozes. Registered even when nothing else is on.
pub struct TodayEraser {
    db: Database,
}

impl TodayEraser {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }
}

impl WorkspaceDataEraser for TodayEraser {
    fn module(&self) -> &'static str {
        "today"
    }

    fn erase_workspace<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<u64, PortError>> {
        Box::pin(async move {
            sqlx::query("DELETE FROM today_snoozes WHERE workspace_id = $1")
                .bind(w.as_str())
                .execute(self.db.pool())
                .await
                .map(|r| r.rows_affected())
                .map_err(|e| {
                    tracing::warn!(error = %e, "today erase failed");
                    PortError::new(ErrorCategory::TransientInfra, "today storage failure")
                })
        })
    }
}
