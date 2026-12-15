#![allow(clippy::unwrap_used, clippy::expect_used)]

use observability::PromText;

#[test]
fn renders_counter_and_gauge_with_help_and_type() {
    let mut out = PromText::new();
    out.counter("jobs_completed_total", "Jobs finished.", 7);
    out.gauge("workers_active", "Running jobs.", 3);
    let text = out.finish();
    assert!(text.contains("# HELP jobs_completed_total Jobs finished.\n"));
    assert!(text.contains("# TYPE jobs_completed_total counter\n"));
    assert!(text.contains("jobs_completed_total 7\n"));
    assert!(text.contains("# TYPE workers_active gauge\n"));
    assert!(text.contains("workers_active 3\n"));
}

#[test]
fn labelled_series_share_one_header_and_escape_values() {
    let mut out = PromText::new();
    out.counter_labelled(
        "jobs_failed_total",
        "Failed jobs.",
        &[
            (&[("outcome", "retry")], 2),
            (&[("outcome", "a\"b\\c\nd")], 1),
        ],
    );
    let text = out.finish();
    assert_eq!(text.matches("# TYPE jobs_failed_total").count(), 1);
    assert!(text.contains("jobs_failed_total{outcome=\"retry\"} 2\n"));
    assert!(text.contains("jobs_failed_total{outcome=\"a\\\"b\\\\c\\nd\"} 1\n"));
}
