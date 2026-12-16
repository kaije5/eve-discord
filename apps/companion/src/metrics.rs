//! Renders the Prometheus scrape from the counters the modules and platform crates keep.
//!
//! Labels are fixed identifiers (queue, ESI rate-limit group, outcome). Ids, URLs, payloads and
//! error text never become labels. A source that cannot be read in time is left out of that
//! scrape (its family has a header and no samples) instead of failing or delaying the response.

use std::sync::Arc;
use std::time::Duration;

use kernel::Queue;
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
        out.finish()
    }
}
