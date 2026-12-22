//! The console: manual-only operation, partial sales, unknown basis, transfers, reconciliation of a
//! real sale with its fees, revoked consent and isolation.

use std::sync::Arc;

use kernel::{
    FinanceConsole, FinanceError, FinanceRecord, LotRequest, ManualClock, SaleRequest,
    TransferRequest, UnixMillis,
};

use crate::testkit::*;
use crate::{FinanceService, JournalKind, PgFinanceStore};

async fn setup(imports: bool) -> (TestDb, PgFinanceStore, FinanceService) {
    let t = test_db().await;
    let store = PgFinanceStore::new(t.db.clone());
    let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let service = FinanceService::new(store.clone(), clock, imports);
    (t, store, service)
}

fn lot_request(quantity: u64, cost: Option<&str>) -> LotRequest {
    LotRequest {
        type_id: TRIT,
        quantity,
        unit_cost: cost.map(str::to_owned),
        fees: "0".into(),
        character_id: None,
        location_id: Some(JITA),
        acquired_at: Some(UnixMillis(NOW - 5 * DAY)),
        category: "unclassified".into(),
        note: String::new(),
    }
}

fn sale_request(quantity: u64, price: &str, fees: Option<&str>) -> SaleRequest {
    SaleRequest {
        type_id: TRIT,
        quantity,
        unit_price: price.into(),
        fees: fees.map(str::to_owned),
        character_id: None,
        location_id: Some(JITA),
        sold_at: Some(UnixMillis(NOW - DAY)),
        category: "unclassified".into(),
        note: String::new(),
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn manual_records_alone_give_a_realized_result_with_no_wallet() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    svc.add_sale(&w, sale_request(100, "8", Some("24")))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert!(!o.imports_enabled && o.sources.is_empty());
    // 100 * 8 = 800 gross, 24 fees, 500 basis.
    assert_eq!(o.sales[0].status, "realized");
    assert_eq!(o.sales[0].profit, Some(27_600));
    assert_eq!(o.realized_total, 27_600);
    assert_eq!(o.unresolved_sales, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_partial_sale_leaves_the_rest_of_the_purchase_unsold() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    svc.add_sale(&w, sale_request(40, "8", Some("0")))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.realized_total, 40 * 300);
    assert_eq!(o.lots[0].remaining, 60);
    assert_eq!(o.unsold_cost, 60 * 500);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sale_without_fees_is_unresolved_until_the_pilot_enters_them() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    svc.add_sale(&w, sale_request(40, "8", None)).await.unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales[0].status, "unresolved");
    assert_eq!(o.sales[0].reason, Some("fees_unreconciled"));
    assert_eq!(
        (o.realized_total, o.unresolved_gross, o.unresolved_sales),
        (0, 32_000, 1)
    );
    let sale = &o.sales[0];
    svc.set_sale_fees(&w, &sale.id, "3.20", sale.version)
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales[0].profit, Some(32_000 - 320 - 20_000));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_unknown_cost_basis_is_never_shown_as_profit() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, None)).await.unwrap();
    svc.add_sale(&w, sale_request(100, "8", Some("0")))
        .await
        .unwrap();
    svc.add_sale(&w, sale_request(10, "8", Some("0")))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert!(o
        .sales
        .iter()
        .all(|s| s.reason == Some("basis_unknown") && s.profit.is_none()));
    assert_eq!(o.realized_total, 0);
    assert_eq!(o.unresolved_gross, 110 * 800);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn transfers_between_own_characters_are_neither_income_nor_cost() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    svc.add_sale(&w, sale_request(40, "8", Some("0")))
        .await
        .unwrap();
    let before = svc.overview(&w).await.unwrap();
    let isk = TransferRequest {
        kind: "isk".into(),
        from_character: CHARACTER,
        to_character: OTHER_CHARACTER,
        type_id: None,
        quantity: None,
        amount: Some("1000000".into()),
        moved_at: None,
        note: String::new(),
    };
    svc.add_transfer(&w, isk.clone()).await.unwrap();
    let goods = TransferRequest {
        kind: "goods".into(),
        type_id: Some(TRIT),
        quantity: Some(60),
        amount: None,
        ..isk.clone()
    };
    svc.add_transfer(&w, goods).await.unwrap();
    let after = svc.overview(&w).await.unwrap();
    assert_eq!(after.transfers.len(), 2);
    assert_eq!(after.realized_total, before.realized_total);
    assert_eq!(after.unsold_cost, before.unsold_cost);
    assert_eq!(after.sales, before.sales);
    // To itself is not a transfer; goods need a type and quantity.
    let same = TransferRequest {
        to_character: CHARACTER,
        ..isk.clone()
    };
    assert!(matches!(
        svc.add_transfer(&w, same).await,
        Err(FinanceError::Invalid(_))
    ));
    let bare = TransferRequest {
        kind: "goods".into(),
        amount: None,
        ..isk
    };
    assert!(matches!(
        svc.add_transfer(&w, bare).await,
        Err(FinanceError::Invalid(_))
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_actual_sale_is_reconciled_with_its_fees_before_a_result_is_shown() {
    let (_t, store, svc) = setup(true).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    // The wallet reports the transaction; its journal has not shown the tax yet.
    let tx = transaction(777, 5, false, NOW - DAY);
    store
        .commit_wallet(&commit(
            NOW,
            vec![tx.clone()],
            vec![journal(
                5,
                JournalKind::MarketTransaction,
                32_000,
                Some(777),
            )],
        ))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales[0].reason, Some("fees_unreconciled"));
    assert_eq!((o.realized_total, o.unresolved_gross), (0, 32_000));
    // The journal catches up: transaction tax and broker fee. Same wallet read twice.
    for _ in 0..2 {
        store
            .commit_wallet(&commit(
                NOW,
                vec![tx.clone()],
                vec![
                    journal(5, JournalKind::MarketTransaction, 32_000, Some(777)),
                    journal(7, JournalKind::TransactionTax, -800, Some(777)),
                    journal(8, JournalKind::BrokersFee, -200, Some(777)),
                ],
            ))
            .await
            .unwrap();
    }
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales.len(), 1);
    assert_eq!(o.sales[0].fees, Some(1_000));
    // Proceeds once (320.00), fees once (10.00), basis 40 * 5.00.
    assert_eq!(o.sales[0].profit, Some(32_000 - 1_000 - 20_000));
    assert_eq!(o.realized_total, 11_000);
    assert_eq!(o.sources.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_journal_that_disagrees_keeps_the_sale_unresolved() {
    let (_t, store, svc) = setup(true).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    store
        .commit_wallet(&commit(
            NOW,
            vec![transaction(777, 5, false, NOW - DAY)],
            vec![
                journal(5, JournalKind::MarketTransaction, 31_000, Some(777)),
                journal(7, JournalKind::TransactionTax, -800, Some(777)),
            ],
        ))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales[0].reason, Some("journal_mismatch"));
    assert_eq!(o.realized_total, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn revoked_wallet_consent_removes_the_import_and_keeps_manual_records() {
    let (_t, store, svc) = setup(true).await;
    let w = ws(WS);
    svc.add_lot(&w, lot_request(100, Some("5"))).await.unwrap();
    svc.add_sale(&w, sale_request(10, "9", Some("0")))
        .await
        .unwrap();
    store
        .commit_wallet(&commit(
            NOW,
            vec![
                transaction(777, 5, false, NOW - DAY),
                transaction(778, 6, true, NOW - DAY),
            ],
            vec![journal(7, JournalKind::TransactionTax, -800, Some(777))],
        ))
        .await
        .unwrap();
    assert_eq!(svc.overview(&w).await.unwrap().sales.len(), 2);
    store.purge_character(&w, character()).await.unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert!(o.sources.is_empty());
    assert_eq!((o.sales.len(), o.lots.len()), (1, 1));
    assert!(o.sales.iter().all(|s| s.origin == "manual"));
    assert_eq!(o.sales[0].profit, Some(10 * 400));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn bad_input_is_refused_with_a_fixed_message() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    for request in [
        lot_request(0, Some("5")),
        lot_request(1, Some("-5")),
        lot_request(1, Some("1e3")),
        lot_request(2_000_000_000_000, Some("5")),
        LotRequest {
            category: "piracy".into(),
            ..lot_request(1, Some("5"))
        },
        LotRequest {
            acquired_at: Some(UnixMillis(NOW + 30 * DAY)),
            ..lot_request(1, Some("5"))
        },
        LotRequest {
            note: "x".repeat(81),
            ..lot_request(1, Some("5"))
        },
    ] {
        assert!(matches!(
            svc.add_lot(&w, request).await,
            Err(FinanceError::Invalid(_))
        ));
    }
    let huge = sale_request(1_000_000_000_000, "90000000000000", None);
    assert!(matches!(
        svc.add_sale(&w, huge).await,
        Err(FinanceError::Invalid(_))
    ));
    assert!(svc.overview(&w).await.unwrap().sales.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_cannot_read_edit_or_delete() {
    let (_t, _s, svc) = setup(false).await;
    let id = svc
        .add_sale(&ws(WS), sale_request(1, "8", None))
        .await
        .unwrap();
    let other = ws(OTHER_WS);
    assert!(svc.overview(&other).await.unwrap().sales.is_empty());
    assert_eq!(
        svc.classify(&other, FinanceRecord::Sale, &id, "gas", 1)
            .await,
        Err(FinanceError::NotFound)
    );
    assert_eq!(
        svc.delete(&other, FinanceRecord::Sale, &id).await,
        Err(FinanceError::NotFound)
    );
    assert_eq!(
        svc.set_sale_fees(&other, &id, "1", 1).await,
        Err(FinanceError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_pilot_classifies_an_activity_and_a_stale_edit_is_refused() {
    let (_t, _s, svc) = setup(false).await;
    let w = ws(WS);
    let id = svc.add_sale(&w, sale_request(1, "8", None)).await.unwrap();
    svc.classify(&w, FinanceRecord::Sale, &id, "gas", 1)
        .await
        .unwrap();
    assert_eq!(
        svc.classify(&w, FinanceRecord::Sale, &id, "pi", 1).await,
        Err(FinanceError::Conflict)
    );
    assert!(matches!(
        svc.classify(&w, FinanceRecord::Sale, &id, "nonsense", 2)
            .await,
        Err(FinanceError::Invalid(_))
    ));
    assert_eq!(svc.overview(&w).await.unwrap().sales[0].category, "gas");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_purchase_row_shows_the_fees_that_settlement_used() {
    let (_t, store, svc) = setup(true).await;
    let w = ws(WS);
    // Imported purchase: stored fees are 0, the journal carries a 3.00 broker fee.
    store
        .commit_wallet(&commit(
            NOW,
            vec![transaction(900, 5, true, NOW - 3 * DAY)],
            vec![journal(6, JournalKind::BrokersFee, -300, Some(900))],
        ))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.lots[0].fees, 300);
    // Sell it all with known fees; the realized result carries the same 3.00 in its basis.
    svc.add_sale(&w, sale_request(40, "8", Some("0")))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!(o.sales[0].basis, 40 * 800 + 300);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_adopted_purchase_keeps_the_pilots_fees_without_a_broker_row() {
    let (_t, store, svc) = setup(true).await;
    let w = ws(WS);
    let mut request = lot_request(40, Some("8"));
    request.fees = "2.50".into();
    request.acquired_at = Some(UnixMillis(NOW - 3 * DAY));
    svc.add_lot(&w, request).await.unwrap();
    store
        .commit_wallet(&commit(
            NOW,
            vec![transaction(900, 5, true, NOW - 3 * DAY)],
            vec![journal(
                5,
                JournalKind::MarketTransaction,
                -32_000,
                Some(900),
            )],
        ))
        .await
        .unwrap();
    let o = svc.overview(&w).await.unwrap();
    assert_eq!((o.lots.len(), o.lots[0].fees), (1, 250));
}
