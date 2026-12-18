use std::future::Future;

use crate::{Database, StorageError};

/// Runs `attempt` again while it fails with [`StorageError::Retryable`], up to `max_attempts`
/// runs in total, then returns the last error.
///
/// `attempt` must begin its own transaction, commit it, and leave no effect outside the
/// database: no network call, no message sent, no clock or random value read inside that
/// the second run would see differently. Rolled-back work is gone, so a rerun starts clean.
/// There is no sleeping: a deadlock victim or a lost serialization race succeeds on the next
/// run because the winner has finished.
pub async fn retry_transaction<T, F, Fut>(
    db: &Database,
    max_attempts: u32,
    mut attempt: F,
) -> Result<T, StorageError>
where
    F: FnMut() -> Fut,
    Fut: Future<Output = Result<T, StorageError>>,
{
    let mut runs = 1;
    loop {
        match attempt().await {
            Err(error) if error.is_retryable() => {
                db.note_error(&error);
                if runs >= max_attempts.max(1) {
                    return Err(error);
                }
                runs += 1;
                db.note_retry();
            }
            other => return other,
        }
    }
}
