//! Minimal Prometheus text exposition (format 0.0.4). Only counters and gauges with a few
//! fixed labels: enough for the metric inventory, no extra dependency.

use std::fmt::Write as _;

/// Builds one scrape response.
#[derive(Debug, Default)]
pub struct PromText(String);

impl PromText {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    pub fn counter(&mut self, name: &str, help: &str, value: u64) {
        self.header(name, help, "counter");
        self.sample(name, &[], value);
    }

    pub fn gauge(&mut self, name: &str, help: &str, value: u64) {
        self.header(name, help, "gauge");
        self.sample(name, &[], value);
    }

    /// One counter family with several label sets. Label names and metric names must be static
    /// identifiers; values are escaped.
    pub fn counter_labelled(&mut self, name: &str, help: &str, series: &[(&[(&str, &str)], u64)]) {
        self.header(name, help, "counter");
        for (labels, value) in series {
            self.sample(name, labels, *value);
        }
    }

    pub fn gauge_labelled(&mut self, name: &str, help: &str, series: &[(&[(&str, &str)], u64)]) {
        self.header(name, help, "gauge");
        for (labels, value) in series {
            self.sample(name, labels, *value);
        }
    }

    pub fn histogram(&mut self, name: &str, help: &str, h: &crate::Histogram) {
        self.header(name, help, "histogram");
        let (buckets, sum) = h.cumulative();
        let count = buckets.last().map_or(0, |(_, c)| *c);
        for (bound, cumulative) in buckets {
            let le = bound.map_or_else(|| "+Inf".to_owned(), |b| b.to_string());
            let _ = writeln!(self.0, "{name}_bucket{{le=\"{le}\"}} {cumulative}");
        }
        let _ = writeln!(self.0, "{name}_sum {sum}");
        let _ = writeln!(self.0, "{name}_count {count}");
    }

    #[must_use]
    pub fn finish(self) -> String {
        self.0
    }

    fn header(&mut self, name: &str, help: &str, kind: &str) {
        // Writing to a String cannot fail.
        let _ = writeln!(self.0, "# HELP {name} {}", help.replace('\n', " "));
        let _ = writeln!(self.0, "# TYPE {name} {kind}");
    }

    fn sample(&mut self, name: &str, labels: &[(&str, &str)], value: u64) {
        self.0.push_str(name);
        if !labels.is_empty() {
            self.0.push('{');
            for (i, (key, val)) in labels.iter().enumerate() {
                if i > 0 {
                    self.0.push(',');
                }
                let _ = write!(self.0, "{key}=\"{}\"", escape(val));
            }
            self.0.push('}');
        }
        let _ = writeln!(self.0, " {value}");
    }
}

fn escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\n' => out.push_str("\\n"),
            c => out.push(c),
        }
    }
    out
}
