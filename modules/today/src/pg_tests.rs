use kernel::{UnixMillis, WorkspaceId};
use platform_storage::testing::TestDb;

use crate::{PgSnoozeStore, SnoozeStore};

const A: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const B: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

async fn seeded() -> (TestDb, PgSnoozeStore) {
    let t = TestDb::migrated().await;
    for w in [A, B] {
        sqlx::query(
            "INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)",
        )
        .bind(w)
        .execute(t.db.pool())
        .await
        .unwrap();
    }
    let store = PgSnoozeStore::new(t.db.clone());
    (t, store)
}

fn w(raw: &str) -> WorkspaceId {
    raw.parse().unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn put_replaces_lists_and_deletes_per_workspace() {
    let (_t, store) = seeded().await;
    store
        .put(&w(A), "k", "e1", UnixMillis(1), 200)
        .await
        .unwrap();
    store
        .put(&w(A), "k", "e2", UnixMillis(2), 200)
        .await
        .unwrap();
    store
        .put(&w(B), "k", "other", UnixMillis(3), 200)
        .await
        .unwrap();
    assert_eq!(
        store.list(&w(A)).await.unwrap(),
        [("k".to_owned(), "e2".to_owned())]
    );
    let removed = store
        .delete(&w(B), &["k".to_owned(), "zz".to_owned()])
        .await
        .unwrap();
    assert_eq!(removed, 1);
    assert_eq!(store.list(&w(A)).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_the_workspace_removes_its_snoozes() {
    use kernel::WorkspaceDataEraser;
    let (t, store) = seeded().await;
    store
        .put(&w(A), "k", "e", UnixMillis(1), 200)
        .await
        .unwrap();
    store
        .put(&w(B), "k", "e", UnixMillis(1), 200)
        .await
        .unwrap();
    let eraser = crate::TodayEraser::new(t.db.clone());
    assert_eq!(eraser.erase_workspace(&w(A)).await.unwrap(), 1);
    assert!(store.list(&w(A)).await.unwrap().is_empty());
    assert_eq!(store.list(&w(B)).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_limit_holds_for_concurrent_snoozes_of_different_keys() {
    use kernel::TodayError;
    let (_t, store) = seeded().await;
    store.put(&w(A), "k0", "e", UnixMillis(1), 2).await.unwrap();
    let store = std::sync::Arc::new(store);
    let mut tasks = Vec::new();
    for i in 1..=8 {
        let store = store.clone();
        tasks.push(tokio::spawn(async move {
            store
                .put(&w(A), &format!("k{i}"), "e", UnixMillis(1), 2)
                .await
        }));
    }
    let mut ok = 0;
    for t in tasks {
        match t.await.unwrap() {
            Ok(()) => ok += 1,
            Err(e) => assert_eq!(e, TodayError::TooMany),
        }
    }
    assert_eq!(ok, 1);
    assert_eq!(store.list(&w(A)).await.unwrap().len(), 2);
    // Replacing an existing key is not a new row, even at the limit.
    store
        .put(&w(A), "k0", "e2", UnixMillis(2), 2)
        .await
        .unwrap();
}
