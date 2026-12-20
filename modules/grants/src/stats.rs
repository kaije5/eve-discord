//! Counters for the metrics scrape (ADR 0029). Labels are fixed identifiers only: an outcome
//! word and, for syncs, the source name. A grant, character, workspace or error text is never a
//! label, so a scrape cannot leak who connected what.

use std::collections::BTreeMap;
use std::sync::Mutex;

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum Family {
    Refresh,
    Sync,
    Purge,
}

type Key = (Family, &'static str, &'static str);

#[derive(Debug, Default)]
pub struct GrantStats {
    counts: Mutex<BTreeMap<Key, u64>>,
}

impl GrantStats {
    fn bump(&self, family: Family, source: &'static str, outcome: &'static str) {
        if let Ok(mut counts) = self.counts.lock() {
            let count = counts.entry((family, source, outcome)).or_default();
            *count = count.saturating_add(1);
        }
    }

    /// One access-token refresh finished: `ok`, `rejected`, `unreadable`, `owner_changed`,
    /// `dropped` or `error`.
    pub fn refresh(&self, outcome: &'static str) {
        self.bump(Family::Refresh, "", outcome);
    }

    /// One sync attempt of `source` finished: `ok`, `rate_limited`, `unauthorized`,
    /// `transient`, `permanent`, `stale` or `token_unavailable`.
    pub fn sync(&self, source: &'static str, outcome: &'static str) {
        self.bump(Family::Sync, source, outcome);
    }

    /// One source purge finished: `ok` or `error`.
    pub fn purge(&self, outcome: &'static str) {
        self.bump(Family::Purge, "", outcome);
    }

    fn family(&self, wanted: Family) -> Vec<(&'static str, &'static str, u64)> {
        self.counts
            .lock()
            .map(|counts| {
                counts
                    .iter()
                    .filter(|((family, _, _), _)| *family == wanted)
                    .map(|((_, source, outcome), n)| (*source, *outcome, *n))
                    .collect()
            })
            .unwrap_or_default()
    }

    #[must_use]
    pub fn refresh_counts(&self) -> Vec<(&'static str, u64)> {
        self.family(Family::Refresh)
            .into_iter()
            .map(|(_, outcome, n)| (outcome, n))
            .collect()
    }

    /// `(source, outcome, count)`.
    #[must_use]
    pub fn sync_counts(&self) -> Vec<(&'static str, &'static str, u64)> {
        self.family(Family::Sync)
    }

    #[must_use]
    pub fn purge_counts(&self) -> Vec<(&'static str, u64)> {
        self.family(Family::Purge)
            .into_iter()
            .map(|(_, outcome, n)| (outcome, n))
            .collect()
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::Ordering;
    use std::time::Duration;

    use kernel::{AccessTokens, EveCharacterId, GrantError, SyncError};

    use super::GrantStats;
    use crate::runner::GrantSyncJob;
    use crate::testkit::*;

    #[test]
    fn counts_group_by_family_and_outcome() {
        let stats = GrantStats::default();
        stats.refresh("ok");
        stats.refresh("ok");
        stats.refresh("rejected");
        stats.sync("assets", "ok");
        stats.purge("error");
        assert_eq!(stats.refresh_counts(), vec![("ok", 2), ("rejected", 1)]);
        assert_eq!(stats.sync_counts(), vec![("assets", "ok", 1)]);
        assert_eq!(stats.purge_counts(), vec![("error", 1)]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn refresh_outcomes_are_counted() {
        let h = harness().await;
        connect(&h).await;
        let character = EveCharacterId::new(CHARACTER);
        h.tokens
            .access_token(&ws(WS), character, "assets")
            .await
            .unwrap();
        h.clock.advance(Duration::from_secs(7200));
        h.sso.refresh_plan.lock().unwrap().fail = Some(GrantError::Rejected(
            "EVE no longer honors this permission.",
        ));
        assert!(h
            .tokens
            .access_token(&ws(WS), character, "assets")
            .await
            .is_err());
        assert_eq!(h.stats.refresh_counts(), vec![("ok", 1), ("rejected", 1)]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn sync_outcomes_are_counted_by_source() {
        let h = harness().await;
        let id = connect(&h).await;
        let job = || GrantSyncJob {
            grant_id: id.to_string(),
            source: "assets".into(),
            expected_generation: 1,
        };
        h.runner.run_job(job()).await.unwrap();
        h.clock.advance(Duration::from_secs(7200));
        *h.source.run_error.lock().unwrap() = Some(SyncError::RateLimited {
            retry_after: Duration::from_secs(30),
        });
        assert!(h.runner.run_job(job()).await.is_err());
        assert_eq!(
            h.stats.sync_counts(),
            vec![("assets", "ok", 1), ("assets", "rate_limited", 1)]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purge_outcomes_are_counted() {
        let h = harness().await;
        let id = connect(&h).await;
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        let again = connect(&h).await;
        h.source.fail_purge.store(true, Ordering::SeqCst);
        h.svc.disconnect(&ws(WS), &again).await.unwrap();
        assert_eq!(h.stats.purge_counts(), vec![("error", 1), ("ok", 1)]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn labels_are_only_fixed_words() {
        let h = harness().await;
        let id = connect(&h).await;
        h.runner
            .run_job(GrantSyncJob {
                grant_id: id.to_string(),
                source: "assets".into(),
                expected_generation: 1,
            })
            .await
            .unwrap();
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        let words: Vec<&str> = h
            .stats
            .refresh_counts()
            .iter()
            .map(|(o, _)| *o)
            .chain(h.stats.sync_counts().iter().flat_map(|(s, o, _)| [*s, *o]))
            .chain(h.stats.purge_counts().iter().map(|(o, _)| *o))
            .collect();
        for word in words {
            assert!(
                word.chars().all(|c| c.is_ascii_lowercase() || c == '_'),
                "{word}"
            );
            assert!(!word.contains(WS) && !word.contains(&CHARACTER.to_string()));
        }
    }
}
