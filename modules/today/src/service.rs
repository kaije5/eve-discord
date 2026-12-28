//! Merges the sources into ranked bands, applies snoozes and prunes the ones whose problem is
//! gone. Nothing is stored about items themselves (ADR 0039).

use std::collections::{HashMap, HashSet};
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Clock, SourceReport, SourceState, TodayConsole,
    TodayError, TodayView, WorkspaceId,
};

use crate::SnoozeStore;

/// The most snoozes one workspace may hold.
pub const SNOOZE_LIMIT: usize = 200;

pub struct TodayService {
    sources: Vec<Arc<dyn AttentionSource>>,
    store: Arc<dyn SnoozeStore>,
    clock: Arc<dyn Clock>,
}

struct Gathered {
    items: Vec<AttentionItem>,
    reports: Vec<SourceReport>,
    answered: HashSet<&'static str>,
}

impl TodayService {
    #[must_use]
    pub fn new(
        sources: Vec<Arc<dyn AttentionSource>>,
        store: Arc<dyn SnoozeStore>,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            sources,
            store,
            clock,
        }
    }

    async fn gather(&self, w: &WorkspaceId) -> Gathered {
        let mut gathered = Gathered {
            items: Vec::new(),
            reports: Vec::new(),
            answered: HashSet::new(),
        };
        for source in &self.sources {
            let module = source.module();
            match source.items(w).await {
                Ok(items) => {
                    gathered.items.extend(items);
                    gathered.answered.insert(module);
                    gathered.reports.push(SourceReport {
                        module,
                        state: SourceState::Ok,
                    });
                }
                Err(AttentionError::Disabled) => {}
                Err(AttentionError::Unavailable) => gathered.reports.push(SourceReport {
                    module,
                    state: SourceState::Unavailable,
                }),
            }
        }
        gathered
    }
}

/// Band, then due time (none last), then the kind's rank, then the key, so the order is stable.
fn rank(items: &mut [AttentionItem]) {
    items.sort_by(|a, b| {
        (a.band, a.due.is_none(), a.due, a.rank, &a.key).cmp(&(
            b.band,
            b.due.is_none(),
            b.due,
            b.rank,
            &b.key,
        ))
    });
}

/// Keys start with the module that issued them (`colonies:extractor:…`).
fn module_of(key: &str) -> &str {
    key.split(':').next().unwrap_or(key)
}

impl TodayConsole for TodayService {
    fn overview<'a>(&'a self, w: &'a WorkspaceId) -> BoxFuture<'a, Result<TodayView, TodayError>> {
        Box::pin(async move {
            let gathered = self.gather(w).await;
            let snoozes: HashMap<String, String> = self.store.list(w).await?.into_iter().collect();
            let current: HashSet<&str> = gathered.items.iter().map(|i| i.key.as_str()).collect();
            let evidence: HashMap<&str, &str> = gathered
                .items
                .iter()
                .map(|i| (i.key.as_str(), i.evidence.as_str()))
                .collect();
            // A snooze ends when its source answered and the problem is gone or its evidence
            // changed. Keeping the row would hide the item again if the evidence ever returned.
            let resolved: Vec<String> = snoozes
                .iter()
                .filter(|(k, e)| {
                    gathered.answered.contains(module_of(k))
                        && (!current.contains(k.as_str())
                            || evidence.get(k.as_str()).is_some_and(|now| now != e))
                })
                .map(|(k, _)| k.clone())
                .collect();
            if !resolved.is_empty() {
                self.store.delete(w, &resolved).await?;
            }
            let (mut hidden, mut shown): (Vec<_>, Vec<_>) = gathered
                .items
                .into_iter()
                .partition(|i| snoozes.get(&i.key).is_some_and(|e| *e == i.evidence));
            rank(&mut shown);
            rank(&mut hidden);
            Ok(TodayView {
                items: shown,
                snoozed: hidden,
                sources: gathered.reports,
            })
        })
    }

    fn snooze<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            let gathered = self.gather(w).await;
            let item = gathered
                .items
                .iter()
                .find(|i| i.key == key)
                .ok_or(TodayError::NotFound)?;
            self.store
                .put(w, key, &item.evidence, self.clock.now(), SNOOZE_LIMIT)
                .await
        })
    }

    fn unsnooze<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            match self.store.delete(w, &[key.to_owned()]).await? {
                0 => Err(TodayError::NotFound),
                _ => Ok(()),
            }
        })
    }
}
