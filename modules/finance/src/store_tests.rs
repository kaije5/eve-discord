//! Store behaviour: idempotent imports, adoption, purging, versions and isolation.

use kernel::{EveCharacterId, UnixMillis};

use crate::testkit::*;
use crate::{Category, FinanceError, JournalKind, Origin, PgFinanceStore};

async fn store() -> (TestDb, PgFinanceStore) {
    let t = test_db().await;
    let store = PgFinanceStore::new(t.db.clone());
    (t, store)
}

async fn count(t: &TestDb, query: &'static str) -> i64 {
    sqlx::query_scalar(query)
        .fetch_one(t.db.pool())
        .await
        .unwrap()
}

fn wallet_batch() -> crate::WalletCommit {
    commit(
        NOW,
        vec![
            transaction(777, 5, false, NOW - DAY),
            transaction(778, 6, true, NOW - 2 * DAY),
        ],
        vec![
            journal(5, JournalKind::MarketTransaction, 3_200, Some(777)),
            journal(7, JournalKind::TransactionTax, -80, Some(777)),
        ],
    )
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn manual_records_round_trip_without_any_wallet() {
    let (_t, store) = store().await;
    let lot_id = store.add_lot(&lot(NOW - 3 * DAY)).await.unwrap();
    let sale_id = store.add_sale(&sale(NOW - DAY)).await.unwrap();
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(
        (snap.lots.len(), snap.sales.len(), snap.sources.len()),
        (1, 1, 0)
    );
    assert_eq!(snap.lots[0].id, lot_id);
    assert_eq!(snap.lots[0].origin, Origin::Manual);
    assert_eq!(snap.sales[0].id, sale_id);
    assert_eq!(snap.sales[0].fees_manual, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_same_wallet_batch_twice_is_stored_once() {
    let (t, store) = store().await;
    let first = store.commit_wallet(&wallet_batch()).await.unwrap();
    assert_eq!(
        (
            first.sales_new,
            first.lots_new,
            first.journal_new,
            first.duplicates
        ),
        (1, 1, 2, 0)
    );
    let second = store.commit_wallet(&wallet_batch()).await.unwrap();
    assert_eq!(
        (second.sales_new, second.lots_new, second.journal_new),
        (0, 0, 0)
    );
    assert_eq!(second.duplicates, 4);
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 1);
    assert_eq!(count(&t, "SELECT count(*) FROM finance_lots").await, 1);
    assert_eq!(count(&t, "SELECT count(*) FROM finance_journal").await, 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_overlapping_batch_adds_only_the_new_rows() {
    let (t, store) = store().await;
    store.commit_wallet(&wallet_batch()).await.unwrap();
    let mut next = wallet_batch();
    next.transactions.push(transaction(900, 8, false, NOW));
    let report = store.commit_wallet(&next).await.unwrap();
    assert_eq!((report.sales_new, report.duplicates), (1, 4));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_wallet_sale_that_matches_one_manual_sale_takes_it_over() {
    let (t, store) = store().await;
    let mut manual = sale(NOW - DAY + 3_600_000);
    manual.category = Category::Gas;
    manual.fees = Some(80);
    let id = store.add_sale(&manual).await.unwrap();
    let report = store.commit_wallet(&wallet_batch()).await.unwrap();
    assert_eq!((report.adopted, report.sales_new), (1, 0));
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(snap.sales.len(), 1);
    let s = &snap.sales[0];
    assert_eq!(
        (s.id.as_str(), s.origin, s.adopted),
        (id.as_str(), Origin::Wallet, true)
    );
    assert_eq!(s.category, Category::Gas);
    assert_eq!(s.fees_manual, Some(80));
    assert_eq!(s.source_ref, Some(777));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_equally_good_manual_candidates_are_not_guessed() {
    let (t, store) = store().await;
    store.add_sale(&sale(NOW - DAY)).await.unwrap();
    store.add_sale(&sale(NOW - DAY)).await.unwrap();
    let report = store.commit_wallet(&wallet_batch()).await.unwrap();
    assert_eq!((report.adopted, report.sales_new), (0, 1));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn purging_a_character_removes_imports_but_keeps_manual_records() {
    let (t, store) = store().await;
    store.add_lot(&lot(NOW - 3 * DAY)).await.unwrap();
    let mut manual = sale(NOW - DAY);
    manual.category = Category::Hauling;
    store.add_sale(&manual).await.unwrap();
    store.commit_wallet(&wallet_batch()).await.unwrap();
    store.purge_character(&ws(WS), character()).await.unwrap();
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(
        (snap.lots.len(), snap.journal.len(), snap.sources.len()),
        (1, 0, 0)
    );
    // The manual sale the wallet had taken over is manual again, with its classification.
    assert_eq!(snap.sales.len(), 1);
    assert_eq!(snap.sales[0].origin, Origin::Manual);
    assert_eq!(snap.sales[0].source_ref, None);
    assert_eq!(snap.sales[0].category, Category::Hauling);
    assert_eq!(
        count(
            &t,
            "SELECT count(*) FROM finance_lots WHERE origin = 'wallet'"
        )
        .await,
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn purging_one_character_leaves_another_characters_import() {
    let (_t, store) = store().await;
    store.commit_wallet(&wallet_batch()).await.unwrap();
    let mut other = wallet_batch();
    other.character = EveCharacterId::new(OTHER_CHARACTER);
    store.commit_wallet(&other).await.unwrap();
    store.purge_character(&ws(WS), character()).await.unwrap();
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(snap.sales.len(), 1);
    assert_eq!(
        snap.sales[0].character,
        Some(EveCharacterId::new(OTHER_CHARACTER))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_nothing_and_cannot_touch_it() {
    let (_t, store) = store().await;
    let id = store.add_sale(&sale(NOW - DAY)).await.unwrap();
    assert!(store
        .snapshot(&ws(OTHER_WS))
        .await
        .unwrap()
        .sales
        .is_empty());
    let r = store
        .classify_sale(&ws(OTHER_WS), &id, Category::Gas, 1, UnixMillis(NOW))
        .await;
    assert_eq!(r, Err(FinanceError::NotFound));
    assert_eq!(
        store.delete_sale(&ws(OTHER_WS), &id).await,
        Err(FinanceError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_edit_with_an_old_version_is_refused() {
    let (_t, store) = store().await;
    let id = store.add_sale(&sale(NOW - DAY)).await.unwrap();
    store
        .classify_sale(&ws(WS), &id, Category::Gas, 1, UnixMillis(NOW))
        .await
        .unwrap();
    let again = store
        .classify_sale(&ws(WS), &id, Category::Pi, 1, UnixMillis(NOW))
        .await;
    assert_eq!(again, Err(FinanceError::Conflict));
    store
        .set_sale_fees(&ws(WS), &id, 100, 2, "pilot", UnixMillis(NOW))
        .await
        .unwrap();
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(snap.sales[0].fees_manual, Some(100));
    assert_eq!(snap.sales[0].fees_author.as_deref(), Some("pilot"));
    assert_eq!(snap.sales[0].version, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_imported_record_cannot_be_deleted_by_hand() {
    let (_t, store) = store().await;
    store.commit_wallet(&wallet_batch()).await.unwrap();
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert_eq!(
        store.delete_sale(&ws(WS), &snap.sales[0].id).await,
        Err(FinanceError::Invalid(
            "imported records cannot be deleted; disconnect the wallet instead"
        ))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_late_import_for_a_deleted_workspace_restores_nothing() {
    let (t, store) = store().await;
    delete_workspace_row(&t.db, WS).await;
    assert_eq!(
        store.commit_wallet(&wallet_batch()).await,
        Err(FinanceError::NotFound)
    );
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_a_workspace_removes_everything_it_owned() {
    let (t, store) = store().await;
    store.add_lot(&lot(NOW - DAY)).await.unwrap();
    store.commit_wallet(&wallet_batch()).await.unwrap();
    let removed = store.erase_workspace(&ws(WS)).await.unwrap();
    assert!(removed >= 5);
    for table in [
        "SELECT count(*) FROM finance_lots",
        "SELECT count(*) FROM finance_sales",
        "SELECT count(*) FROM finance_journal",
        "SELECT count(*) FROM finance_sources",
    ] {
        assert_eq!(count(&t, table).await, 0);
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_wallet_sales_for_one_manual_sale_do_not_pick_a_winner() {
    let (t, store) = store().await;
    let mut manual = sale(NOW - DAY);
    manual.fees = Some(80);
    store.add_sale(&manual).await.unwrap();
    // Two identical trades in one read: either could be the pilot's record.
    let batch = commit(
        NOW,
        vec![
            transaction(777, 5, false, NOW - DAY),
            transaction(778, 6, false, NOW - DAY),
        ],
        vec![],
    );
    let report = store.commit_wallet(&batch).await.unwrap();
    assert_eq!((report.adopted, report.sales_new), (0, 2));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 3);
    let snap = store.snapshot(&ws(WS)).await.unwrap();
    assert!(snap.sales.iter().filter(|s| s.adopted).count() == 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_later_twin_in_another_read_also_blocks_adoption() {
    let (t, store) = store().await;
    // The first twin arrives before the pilot records anything.
    store
        .commit_wallet(&commit(
            NOW,
            vec![transaction(777, 5, false, NOW - DAY)],
            vec![],
        ))
        .await
        .unwrap();
    store.add_sale(&sale(NOW - DAY)).await.unwrap();
    let report = store
        .commit_wallet(&commit(
            NOW,
            vec![transaction(778, 6, false, NOW - DAY)],
            vec![],
        ))
        .await
        .unwrap();
    assert_eq!((report.adopted, report.sales_new), (0, 1));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sales").await, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_wallet_purchases_for_one_manual_purchase_do_not_pick_a_winner() {
    let (t, store) = store().await;
    let mut manual = lot(NOW - DAY);
    manual.quantity = 40;
    manual.unit_cost = Some(800);
    manual.fees = 250;
    store.add_lot(&manual).await.unwrap();
    let report = store
        .commit_wallet(&commit(
            NOW,
            vec![
                transaction(900, 5, true, NOW - DAY),
                transaction(901, 6, true, NOW - DAY),
            ],
            vec![],
        ))
        .await
        .unwrap();
    assert_eq!((report.adopted, report.lots_new), (0, 2));
    assert_eq!(count(&t, "SELECT count(*) FROM finance_lots").await, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_import_that_would_pass_the_record_limit_is_refused_whole() {
    let (t, store) = store().await;
    sqlx::query(
        "INSERT INTO finance_sales (sale_id, workspace_id, origin, type_id, quantity, unit_price,
             sold_at, version, author, created_at, updated_at)
         SELECT lpad(to_hex(n), 32, '0'), $1, 'manual', 34, 1, 1, 0, 1, 'pilot', 0, 0
         FROM generate_series(1, $2) AS n",
    )
    .bind(WS)
    .bind(crate::pg::MAX_RECORDS - 1)
    .execute(t.db.pool())
    .await
    .unwrap();
    let batch = commit(
        NOW,
        vec![
            transaction(777, 5, false, NOW - DAY),
            transaction(778, 6, false, NOW - 2 * DAY),
        ],
        vec![],
    );
    let err = store.commit_wallet(&batch).await.unwrap_err();
    assert!(matches!(err, FinanceError::Invalid(_)), "{err:?}");
    // All or nothing: no half batch, no journal rows, no source marker.
    assert_eq!(
        count(
            &t,
            "SELECT count(*) FROM finance_sales WHERE origin = 'wallet'"
        )
        .await,
        0
    );
    assert_eq!(count(&t, "SELECT count(*) FROM finance_sources").await, 0);
    // A batch that fits is still accepted.
    let fits = commit(NOW, vec![transaction(777, 5, false, NOW - DAY)], vec![]);
    assert_eq!(store.commit_wallet(&fits).await.unwrap().sales_new, 1);
}
