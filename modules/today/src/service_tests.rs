use std::sync::Arc;

use kernel::{
    AttentionError, Band, ManualClock, SourceState, TodayConsole, TodayError, UnixMillis,
};

use crate::testkit::{item, ws, MemorySnoozes, StubSource};
use crate::{SnoozeStore, TodayService, SNOOZE_LIMIT};

fn service(sources: Vec<Arc<StubSource>>) -> (TodayService, Arc<MemorySnoozes>) {
    let store = Arc::new(MemorySnoozes::default());
    let svc = TodayService::new(
        sources.into_iter().map(|s| s as Arc<_>).collect(),
        store.clone(),
        Arc::new(ManualClock::new(UnixMillis(1_000))),
    );
    (svc, store)
}

fn keys(items: &[kernel::AttentionItem]) -> Vec<&str> {
    items.iter().map(|i| i.key.as_str()).collect()
}

#[tokio::test]
async fn ranks_by_band_then_due_then_rank_then_key() {
    let s = StubSource::new(
        "m",
        Ok(vec![
            item("m", "worth", Band::WorthALook, None, 1),
            item("m", "none-b", Band::NeedsNow, None, 1),
            item("m", "none-a", Band::NeedsNow, None, 1),
            item("m", "later", Band::NeedsNow, Some(5_000), 1),
            item("m", "overdue", Band::NeedsNow, Some(10), 9),
            item("m", "tie-low-rank", Band::NeedsNow, Some(5_000), 0),
            item("m", "blocked", Band::Blocked, None, 1),
        ]),
    );
    let (svc, _) = service(vec![s]);
    let view = svc.overview(&ws()).await.unwrap();
    assert_eq!(
        keys(&view.items),
        [
            "overdue",
            "tie-low-rank",
            "later",
            "none-a",
            "none-b",
            "blocked",
            "worth"
        ]
    );
}

#[tokio::test]
async fn disabled_source_is_omitted_and_unavailable_is_reported() {
    let ok = StubSource::new("ok", Ok(vec![item("ok", "k", Band::NeedsNow, None, 1)]));
    let off = StubSource::new("off", Err(AttentionError::Disabled));
    let bad = StubSource::new("bad", Err(AttentionError::Unavailable));
    let (svc, _) = service(vec![ok, off, bad]);
    let view = svc.overview(&ws()).await.unwrap();
    assert_eq!(keys(&view.items), ["k"]);
    let reports: Vec<_> = view.sources.iter().map(|r| (r.module, r.state)).collect();
    assert_eq!(
        reports,
        [("ok", SourceState::Ok), ("bad", SourceState::Unavailable)]
    );
}

#[tokio::test]
async fn snooze_hides_until_evidence_changes() {
    let s = StubSource::new("m", Ok(vec![item("m", "k", Band::NeedsNow, None, 1)]));
    let (svc, _) = service(vec![s.clone()]);
    svc.snooze(&ws(), "k").await.unwrap();
    let hidden = svc.overview(&ws()).await.unwrap();
    assert!(hidden.items.is_empty());
    assert_eq!(keys(&hidden.snoozed), ["k"]);
    // Still hidden on every refresh.
    assert!(svc.overview(&ws()).await.unwrap().items.is_empty());

    let mut changed = item("m", "k", Band::NeedsNow, None, 1);
    changed.evidence = "b".to_owned();
    s.set(Ok(vec![changed]));
    let back = svc.overview(&ws()).await.unwrap();
    assert_eq!(keys(&back.items), ["k"]);
    assert!(back.snoozed.is_empty());
}

#[tokio::test]
async fn snooze_of_unknown_key_is_not_found_and_stores_nothing() {
    let s = StubSource::new("m", Ok(vec![item("m", "k", Band::NeedsNow, None, 1)]));
    let (svc, store) = service(vec![s]);
    assert_eq!(svc.snooze(&ws(), "nope").await, Err(TodayError::NotFound));
    assert!(store.list(&ws()).await.unwrap().is_empty());
}

#[tokio::test]
async fn resolved_item_prunes_its_snooze_but_a_failed_source_does_not() {
    let s = StubSource::new("m", Ok(vec![item("m", "m:k", Band::NeedsNow, None, 1)]));
    let (svc, store) = service(vec![s.clone()]);
    svc.snooze(&ws(), "m:k").await.unwrap();

    s.set(Err(AttentionError::Unavailable));
    svc.overview(&ws()).await.unwrap();
    assert_eq!(store.list(&ws()).await.unwrap().len(), 1);

    s.set(Ok(vec![]));
    svc.overview(&ws()).await.unwrap();
    assert!(store.list(&ws()).await.unwrap().is_empty());

    // The problem comes back: the old click does not hide it.
    s.set(Ok(vec![item("m", "m:k", Band::NeedsNow, None, 1)]));
    assert_eq!(keys(&svc.overview(&ws()).await.unwrap().items), ["m:k"]);
}

#[tokio::test]
async fn snooze_limit_is_enforced() {
    let many = (0..=SNOOZE_LIMIT)
        .map(|i| item("m", &format!("k{i:04}"), Band::WorthALook, None, 1))
        .collect();
    let s = StubSource::new("m", Ok(many));
    let (svc, _) = service(vec![s]);
    for i in 0..SNOOZE_LIMIT {
        svc.snooze(&ws(), &format!("k{i:04}")).await.unwrap();
    }
    assert_eq!(
        svc.snooze(&ws(), &format!("k{SNOOZE_LIMIT:04}")).await,
        Err(TodayError::TooMany)
    );
    // Snoozing an already snoozed key again is not a new row.
    svc.snooze(&ws(), "k0000").await.unwrap();
}

#[tokio::test]
async fn unsnooze_returns_the_item_and_a_missing_one_is_not_found() {
    let s = StubSource::new("m", Ok(vec![item("m", "k", Band::NeedsNow, None, 1)]));
    let (svc, _) = service(vec![s]);
    svc.snooze(&ws(), "k").await.unwrap();
    svc.unsnooze(&ws(), "k").await.unwrap();
    assert_eq!(keys(&svc.overview(&ws()).await.unwrap().items), ["k"]);
    assert_eq!(svc.unsnooze(&ws(), "k").await, Err(TodayError::NotFound));
}

#[tokio::test]
async fn changed_evidence_drops_the_old_snooze_so_a_return_to_it_is_shown() {
    let s = StubSource::new("m", Ok(vec![item("m", "m:k", Band::NeedsNow, None, 1)]));
    let (svc, store) = service(vec![s.clone()]);
    svc.snooze(&ws(), "m:k").await.unwrap();

    let mut changed = item("m", "m:k", Band::NeedsNow, None, 1);
    changed.evidence = "b".to_owned();
    s.set(Ok(vec![changed]));
    assert_eq!(keys(&svc.overview(&ws()).await.unwrap().items), ["m:k"]);
    // The stale row is gone, so it neither counts toward the limit nor hides the old evidence.
    assert!(store.list(&ws()).await.unwrap().is_empty());

    s.set(Ok(vec![item("m", "m:k", Band::NeedsNow, None, 1)]));
    let back = svc.overview(&ws()).await.unwrap();
    assert_eq!(keys(&back.items), ["m:k"]);
    assert!(back.snoozed.is_empty());
}
