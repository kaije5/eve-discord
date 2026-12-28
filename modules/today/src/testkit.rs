//! Stub sources and an in-memory snooze store for the service tests.
#![allow(dead_code)]

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, TodayError, UnixMillis, WorkspaceId,
};

use crate::SnoozeStore;

pub const WS: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";

pub fn ws() -> WorkspaceId {
    WS.parse().unwrap()
}

pub fn item(
    source: &'static str,
    key: &str,
    band: Band,
    due: Option<i64>,
    rank: u8,
) -> AttentionItem {
    AttentionItem {
        key: key.to_owned(),
        source,
        band,
        rank,
        due: due.map(UnixMillis),
        title: format!("title {key}"),
        detail: None,
        link: "/app/x".to_owned(),
        observed_at: None,
        evidence: "a".to_owned(),
    }
}

pub struct StubSource {
    module: &'static str,
    answer: Mutex<Result<Vec<AttentionItem>, AttentionError>>,
}

impl StubSource {
    pub fn new(
        module: &'static str,
        answer: Result<Vec<AttentionItem>, AttentionError>,
    ) -> Arc<Self> {
        Arc::new(Self {
            module,
            answer: Mutex::new(answer),
        })
    }

    pub fn set(&self, answer: Result<Vec<AttentionItem>, AttentionError>) {
        *self.answer.lock().unwrap() = answer;
    }
}

impl AttentionSource for StubSource {
    fn module(&self) -> &'static str {
        self.module
    }

    fn items<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move { self.answer.lock().unwrap().clone() })
    }
}

#[derive(Default)]
pub struct MemorySnoozes {
    rows: Mutex<BTreeMap<(String, String), String>>,
}

impl SnoozeStore for MemorySnoozes {
    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<(String, String)>, TodayError>> {
        Box::pin(async move {
            Ok(self
                .rows
                .lock()
                .unwrap()
                .iter()
                .filter(|((ws, _), _)| ws == w.as_str())
                .map(|((_, k), e)| (k.clone(), e.clone()))
                .collect())
        })
    }

    fn put<'a>(
        &'a self,
        w: &'a WorkspaceId,
        key: &'a str,
        evidence: &'a str,
        _now: UnixMillis,
        limit: usize,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            let mut rows = self.rows.lock().unwrap();
            let id = (w.as_str().to_owned(), key.to_owned());
            let count = rows.keys().filter(|(ws, _)| ws == w.as_str()).count();
            if !rows.contains_key(&id) && count >= limit {
                return Err(TodayError::TooMany);
            }
            rows.insert((w.as_str().to_owned(), key.to_owned()), evidence.to_owned());
            Ok(())
        })
    }

    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        keys: &'a [String],
    ) -> BoxFuture<'a, Result<u64, TodayError>> {
        Box::pin(async move {
            let mut rows = self.rows.lock().unwrap();
            let mut n = 0;
            for k in keys {
                if rows.remove(&(w.as_str().to_owned(), k.clone())).is_some() {
                    n += 1;
                }
            }
            Ok(n)
        })
    }
}
