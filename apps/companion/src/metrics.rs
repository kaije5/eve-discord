//! Renders the Prometheus scrape from the counters the modules and platform crates keep.
//!
//! Labels are fixed identifiers (queue, ESI rate-limit group, outcome). Ids, URLs, payloads and
//! error text never become labels. A source that cannot be read in time is left out of that
//! scrape (its family has a header and no samples) instead of failing or delaying the response.

use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, Queue};
use market_alerts::{Evaluator, NotificationWorker};
use market_data::MarketReader;
use observability::PromText;
use platform_eve::{EsiOutcome, EsiStats};
use platform_jobs::{JobMetrics, Keys, RedisPool, Streams};
use platform_storage::{outbox, Database};

/// Longest a single source may take per scrape.
const SOURCE_TIMEOUT: Duration = Duration::from_secs(2);

#[derive(Clone)]
pub struct MetricSources {
    pub jobs: Arc<JobMetrics>,
    pub esi: Arc<EsiStats>,
    pub db: Database,
    pub redis: RedisPool,
    pub keys: Keys,
    pub reader: Arc<MarketReader>,
    pub evaluator: Arc<Evaluator>,
    pub delivery: Arc<NotificationWorker>,
    /// Present only when grants are enabled.
    pub grants: Option<GrantMetrics>,
    /// Live clock for the age of the newest monitoring sample.
    pub clock: Arc<dyn Clock>,
}

/// What the scrape reads from the grants module. Every label is a fixed word: never a
/// character, workspace, grant id or key id.
#[derive(Clone)]
pub struct GrantMetrics {
    pub store: Arc<grants::SqliteGrantStore>,
    pub stats: Arc<grants::GrantStats>,
    pub rotation: Arc<grants::KeyRotation>,
}

impl MetricSources {
    pub async fn render(&self) -> String {
        let mut out = PromText::new();
        let jobs = self.jobs.snapshot();
        out.counter(
            "jobs_queued_total",
            "Jobs this process started running.",
            jobs.started,
        );
        out.counter(
            "jobs_completed_total",
            "Jobs that finished successfully.",
            jobs.succeeded,
        );
        out.counter_labelled(
            "jobs_failed_total",
            "Job attempts that failed, by what happened next.",
            &[
                (&[("outcome", "retry")], jobs.retried),
                (&[("outcome", "dead_letter")], jobs.dead_lettered),
            ],
        );
        out.counter(
            "jobs_duplicate_total",
            "Jobs skipped because they already finished.",
            jobs.skipped_duplicate,
        );
        out.histogram(
            "job_duration_seconds",
            "Handler run time of every job attempt.",
            self.jobs.duration(),
        );
        out.gauge("workers_active", "Jobs running now.", jobs.in_flight);
        out.gauge(
            "workers_active_max",
            "Most jobs running at once.",
            jobs.max_in_flight,
        );

        // One shared deadline: a dead Redis delays the scrape by SOURCE_TIMEOUT once, not per queue.
        let reads = Queue::ALL.map(|queue| async move {
            Streams::depth(&self.redis, &self.keys, queue)
                .await
                .ok()
                .map(|n| (queue.stream_suffix(), n))
        });
        let depth: Vec<(&str, u64)> =
            tokio::time::timeout(SOURCE_TIMEOUT, futures_util::future::join_all(reads))
                .await
                .map(|all| all.into_iter().flatten().collect())
                .unwrap_or_default();
        let depth: Vec<_> = depth.iter().map(|(q, n)| ([("queue", *q)], *n)).collect();
        let series: Vec<(&[(&str, &str)], u64)> = depth.iter().map(|(l, n)| (&l[..], *n)).collect();
        out.gauge_labelled("job_queue_depth", "Outstanding jobs per queue.", &series);

        let esi = self.esi.snapshot();
        let requests: Vec<_> = esi
            .iter()
            .map(|(g, o, n)| ([("group", g.as_str()), ("outcome", o.label())], *n))
            .collect();
        let series: Vec<(&[(&str, &str)], u64)> =
            requests.iter().map(|(l, n)| (&l[..], *n)).collect();
        out.counter_labelled(
            "esi_requests_total",
            "ESI requests by rate-limit group and outcome.",
            &series,
        );
        let sum = |wanted: EsiOutcome| {
            esi.iter()
                .filter(|(_, o, _)| *o == wanted)
                .map(|(_, _, n)| *n)
                .sum::<u64>()
        };
        out.counter(
            "esi_rate_limited_total",
            "Requests ESI refused with 429 or 420.",
            sum(EsiOutcome::RateLimited),
        );
        out.counter_labelled(
            "cache_hits_total",
            "Requests answered from stored data.",
            &[(
                &[("cache", "esi_not_modified")],
                sum(EsiOutcome::NotModified),
            )],
        );

        let age = tokio::time::timeout(SOURCE_TIMEOUT, self.reader.data_age())
            .await
            .ok()
            .and_then(Result::ok);
        let oldest: Vec<(&[(&str, &str)], u64)> = age
            .and_then(|a| a.oldest)
            .map(|d| (&[][..], d.as_secs()))
            .into_iter()
            .collect();
        out.gauge_labelled(
            "market_data_age_seconds",
            "Age of the stalest order snapshot among markets in demand.",
            &oldest,
        );
        let counts: Vec<(&[(&str, &str)], u64)> = age
            .into_iter()
            .map(|a| (&[][..], a.without_snapshot))
            .collect();
        out.gauge_labelled(
            "market_data_without_snapshot",
            "Markets in demand that have no snapshot yet.",
            &counts,
        );

        let evaluation = self.evaluator.counts();
        out.counter_labelled(
            "alerts_triggered_total",
            "Alert crossings recorded, by delivery decision.",
            &[
                (&[("outcome", "triggered")], evaluation.triggered),
                (&[("outcome", "suppressed")], evaluation.suppressed),
            ],
        );
        let sent = self.delivery.metrics();
        out.counter(
            "notifications_sent_total",
            "Notifications delivered.",
            sent.sent,
        );
        out.counter_labelled(
            "notifications_failed_total",
            "Notification attempts that failed, by what happened next.",
            &[
                (&[("outcome", "retry")], sent.retried),
                (&[("outcome", "terminal")], sent.failed),
            ],
        );

        if let Some(g) = &self.grants {
            render_grants(&mut out, g).await;
        }

        let pending: Vec<(&[(&str, &str)], u64)> =
            tokio::time::timeout(SOURCE_TIMEOUT, outbox::pending_count(&self.db))
                .await
                .ok()
                .and_then(Result::ok)
                .map(|n| (&[][..], n))
                .into_iter()
                .collect();
        out.gauge_labelled("outbox_pending", "Outbox rows not yet published.", &pending);
        out.histogram(
            "sqlite_write_duration_seconds",
            "Time write transactions waited for the SQLite write lock.",
            self.db.write_wait(),
        );
        render_monitoring(&mut out, &self.db, &*self.clock).await;
        out.finish()
    }
}

/// Read live at every scrape: a stopped sampler shows as a growing age. A failed or timed-out
/// read leaves its metrics out; it never stands in for a value (no sample, no open incidents).
async fn render_monitoring(out: &mut PromText, db: &Database, clock: &dyn Clock) {
    let (current, open) = tokio::time::timeout(SOURCE_TIMEOUT, async {
        let current = platform_storage::monitoring::current(db)
            .await
            .ok()
            .flatten();
        let open = platform_storage::monitoring::open_incident_counts(db)
            .await
            .ok();
        (current, open)
    })
    .await
    .unwrap_or_default();
    crate::sampler::render_metrics(out, current.as_ref(), open.as_ref(), clock.now());
}

async fn render_grants(out: &mut PromText, g: &GrantMetrics) {
    let status = tokio::time::timeout(SOURCE_TIMEOUT, g.store.status_counts())
        .await
        .ok()
        .and_then(Result::ok)
        .unwrap_or_default();
    let rows: Vec<_> = status
        .iter()
        .map(|(s, n)| {
            let label = match s {
                kernel::GrantStatus::Active => "active",
                kernel::GrantStatus::NeedsReauth => "needs_reauth",
            };
            ([("status", label)], *n)
        })
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = rows.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.gauge_labelled("grants_total", "Stored grants by status.", &series);

    let refresh: Vec<_> = g
        .stats
        .refresh_counts()
        .into_iter()
        .map(|(o, n)| ([("outcome", o)], n))
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = refresh.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.counter_labelled(
        "grants_refresh_total",
        "Access token refreshes by outcome.",
        &series,
    );
    let sync: Vec<_> = g
        .stats
        .sync_counts()
        .into_iter()
        .map(|(s, o, n)| ([("source", s), ("outcome", o)], n))
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = sync.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.counter_labelled(
        "grants_sync_total",
        "Grant sync runs by source and outcome.",
        &series,
    );
    let purge: Vec<_> = g
        .stats
        .purge_counts()
        .into_iter()
        .map(|(o, n)| ([("outcome", o)], n))
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = purge.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.counter_labelled(
        "grants_purge_total",
        "Data purges after disconnects and stale syncs, by outcome.",
        &series,
    );
    let keys = tokio::time::timeout(SOURCE_TIMEOUT, g.rotation.row_counts())
        .await
        .ok()
        .and_then(Result::ok);
    let key_rows: Vec<_> = keys
        .into_iter()
        .flat_map(|(current, old)| [([("state", "current")], current), ([("state", "old")], old)])
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = key_rows.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.gauge_labelled(
        "grants_key_rows",
        "Stored credentials sealed with the current key and with an older one.",
        &series,
    );
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::expect_used)]

    use std::sync::Arc;
    use std::time::Duration;

    use kernel::ManualClock;
    use observability::PromText;
    use platform_storage::{Database, StorageConfig};

    use super::{render_grants, render_monitoring, GrantMetrics};

    async fn metrics(dir: &tempfile::TempDir) -> GrantMetrics {
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("m.db"),
            max_connections: 2,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
        let store = Arc::new(grants::SqliteGrantStore::new(db));
        let clock = Arc::new(ManualClock::new(kernel::UnixMillis(1_000)));
        GrantMetrics {
            rotation: Arc::new(grants::KeyRotation::new(
                store.clone(),
                Arc::new(grants::KeyRing::new([7; 32], None)),
                clock,
            )),
            stats: Arc::new(grants::GrantStats::default()),
            store,
        }
    }

    #[tokio::test]
    async fn metrics_have_no_character_or_workspace_label() {
        let dir = tempfile::tempdir().unwrap();
        let g = metrics(&dir).await;
        g.stats.refresh("ok");
        g.stats.sync("assets", "rate_limited");
        g.stats.purge("error");
        let mut out = PromText::new();
        render_grants(&mut out, &g).await;
        let text = out.finish();
        for family in [
            "grants_total",
            "grants_refresh_total{outcome=\"ok\"} 1",
            "grants_sync_total{source=\"assets\",outcome=\"rate_limited\"} 1",
            "grants_purge_total{outcome=\"error\"} 1",
            "grants_key_rows{state=\"current\"} 0",
            "grants_key_rows{state=\"old\"} 0",
        ] {
            assert!(text.contains(family), "missing {family} in:\n{text}");
        }
        for forbidden in ["character", "workspace", "grant_id", "key_id", "owner"] {
            assert!(
                !text.contains(forbidden),
                "{forbidden} leaked into:\n{text}"
            );
        }
    }

    #[tokio::test]
    async fn an_unreadable_incident_table_omits_the_open_incident_metric() {
        let dir = tempfile::tempdir().unwrap();
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("m.db"),
            max_connections: 2,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
        let clock = ManualClock::new(kernel::UnixMillis(1_000));

        let mut out = PromText::new();
        render_monitoring(&mut out, &db, &clock).await;
        let healthy = out.finish();
        assert!(
            healthy.contains("monitoring_open_incidents{severity=\"failing\"} 0"),
            "{healthy}"
        );

        // Simulate a failing read: the table is gone, so the count cannot be read.
        sqlx::query("DROP TABLE monitoring_incidents")
            .execute(db.pool())
            .await
            .unwrap();
        let mut out = PromText::new();
        render_monitoring(&mut out, &db, &clock).await;
        let broken = out.finish();
        assert!(!broken.contains("monitoring_open_incidents"), "{broken}");
    }
}
