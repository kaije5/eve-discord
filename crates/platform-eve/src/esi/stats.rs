//! Request counters for metrics. Labels are the rate-limit group and a fixed outcome, so the
//! series count stays small.

use std::collections::BTreeMap;
use std::sync::atomic::{AtomicI64, Ordering};
use std::sync::Mutex;

use super::EsiError;

/// What one ESI request ended as.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum EsiOutcome {
    Ok,
    /// `304`: the stored copy is still current (a conditional-request cache hit).
    NotModified,
    /// `429`/`420` from ESI.
    RateLimited,
    /// Held back locally by the shared budget; no request was sent.
    Throttled,
    Error,
}

impl EsiOutcome {
    #[must_use]
    pub fn label(self) -> &'static str {
        match self {
            Self::Ok => "ok",
            Self::NotModified => "not_modified",
            Self::RateLimited => "rate_limited",
            Self::Throttled => "throttled",
            Self::Error => "error",
        }
    }
}

/// `(group, outcome)` counts since process start.
#[derive(Debug)]
pub struct EsiStats {
    counts: Mutex<BTreeMap<(String, EsiOutcome), u64>>,
    /// Unix milliseconds of the last `200` or `304`; `NONE` before the first.
    last_success: AtomicI64,
}

const NONE: i64 = i64::MIN;

impl Default for EsiStats {
    fn default() -> Self {
        Self {
            counts: Mutex::default(),
            last_success: AtomicI64::new(NONE),
        }
    }
}

impl EsiStats {
    pub(crate) fn record(
        &self,
        group: &str,
        result: &Result<super::EsiResponse, EsiError>,
        now: kernel::UnixMillis,
    ) {
        let outcome = match result {
            Ok(r) if r.status == 304 => EsiOutcome::NotModified,
            Ok(_) => EsiOutcome::Ok,
            Err(EsiError::RateLimited { .. }) => EsiOutcome::RateLimited,
            Err(EsiError::Throttled { .. }) => EsiOutcome::Throttled,
            Err(_) => EsiOutcome::Error,
        };
        // A poisoned lock only means another thread panicked mid-increment; counts stay usable.
        if matches!(outcome, EsiOutcome::Ok | EsiOutcome::NotModified) {
            self.last_success.fetch_max(now.as_i64(), Ordering::Relaxed);
        }
        let mut map = self
            .counts
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        *map.entry((group.to_owned(), outcome)).or_insert(0) += 1;
    }

    /// The last time ESI answered a request successfully (`200` or `304`), or `None` before the
    /// first one. Failures and local throttling never move it.
    #[must_use]
    pub fn last_success(&self) -> Option<kernel::UnixMillis> {
        match self.last_success.load(Ordering::Relaxed) {
            NONE => None,
            ms => Some(kernel::UnixMillis(ms)),
        }
    }

    #[must_use]
    pub fn snapshot(&self) -> Vec<(String, EsiOutcome, u64)> {
        let map = self
            .counts
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        map.iter().map(|((g, o), n)| (g.clone(), *o, *n)).collect()
    }
}
