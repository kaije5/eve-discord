#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};

use common::{load, text};
use futures_util::future::BoxFuture;
use kernel::{
    AttentionError, AttentionItem, AttentionSource, Band, ManualClock, SourceState, TodayConsole,
    TodayError, UnixMillis, WorkspaceId,
};
use serde_json::Value;
use today::{SnoozeStore, TodayService};

const WS_A: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
const WS_B: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

fn leak(s: &str) -> &'static str {
    Box::leak(s.to_owned().into_boxed_str())
}

fn item(v: &Value) -> AttentionItem {
    AttentionItem {
        key: text(v, "key").to_owned(),
        source: leak(text(v, "source")),
        band: match text(v, "band") {
            "needs_now" => Band::NeedsNow,
            "blocked" => Band::Blocked,
            _ => Band::WorthALook,
        },
        rank: v["rank"].as_u64().unwrap().try_into().unwrap(),
        due: v["due_unix_ms"]
            .as_str()
            .map(|s| UnixMillis(s.parse().unwrap())),
        title: text(v, "title").to_owned(),
        detail: v["detail"].as_str().map(str::to_owned),
        link: text(v, "link").to_owned(),
        observed_at: v["observed_at_unix_ms"]
            .as_str()
            .map(|s| UnixMillis(s.parse().unwrap())),
        evidence: text(v, "evidence").to_owned(),
    }
}

fn answer(v: &Value) -> Result<Vec<AttentionItem>, AttentionError> {
    if let Some(e) = v["error"].as_str() {
        return Err(match e {
            "disabled" => AttentionError::Disabled,
            _ => AttentionError::Unavailable,
        });
    }
    let mut items: Vec<AttentionItem> = v["items"].as_array().unwrap().iter().map(item).collect();
    if let Some(g) = v.get("generate") {
        for i in 0..g["count"].as_u64().unwrap() {
            items.push(item(&serde_json::json!({
                "key": format!("{}{i}", text(g, "key_prefix")), "source": text(g, "key_prefix").split(':').next().unwrap(),
                "band": text(g, "band"), "rank": 1, "due_unix_ms": null, "title": text(g, "title"),
                "detail": null, "link": text(g, "link"), "observed_at_unix_ms": null, "evidence": text(g, "evidence"),
            })));
        }
    }
    Ok(items)
}

struct Source {
    module: &'static str,
    answer: Mutex<Result<Vec<AttentionItem>, AttentionError>>,
}

impl AttentionSource for Source {
    fn module(&self) -> &'static str {
        self.module
    }
    fn items<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<AttentionItem>, AttentionError>> {
        Box::pin(async move {
            let a = self.answer.lock().unwrap().clone();
            // The cases give answers for workspace a; workspace b has nothing.
            match (a, w.as_str() == WS_A) {
                (Ok(items), true) => Ok(items),
                (Ok(_), false) => Ok(vec![]),
                (err, _) => err,
            }
        })
    }
}

#[derive(Default)]
struct Snoozes(Mutex<BTreeMap<(String, String), String>>);

impl SnoozeStore for Snoozes {
    fn list<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<(String, String)>, TodayError>> {
        Box::pin(async move {
            Ok(self
                .0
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
            let mut rows = self.0.lock().unwrap();
            let id = (w.as_str().to_owned(), key.to_owned());
            let count = rows.keys().filter(|(ws, _)| ws == w.as_str()).count();
            if !rows.contains_key(&id) && count >= limit {
                return Err(TodayError::TooMany);
            }
            rows.insert(id, evidence.to_owned());
            Ok(())
        })
    }
    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        keys: &'a [String],
    ) -> BoxFuture<'a, Result<u64, TodayError>> {
        Box::pin(async move {
            let mut rows = self.0.lock().unwrap();
            Ok(keys
                .iter()
                .filter(|k| {
                    rows.remove(&(w.as_str().to_owned(), (*k).clone()))
                        .is_some()
                })
                .count() as u64)
        })
    }
}

fn ws(name: &str) -> WorkspaceId {
    (if name == "a" { WS_A } else { WS_B }).parse().unwrap()
}

fn keys(items: &[AttentionItem]) -> Vec<String> {
    items.iter().map(|i| i.key.clone()).collect()
}

fn strings(v: &Value) -> Vec<String> {
    v.as_array()
        .unwrap()
        .iter()
        .map(|k| k.as_str().unwrap().to_owned())
        .collect()
}

fn outcome(r: Result<(), TodayError>) -> Value {
    match r {
        Ok(()) => serde_json::json!({"ok": true}),
        Err(TodayError::NotFound) => serde_json::json!({"err": "not_found"}),
        Err(TodayError::TooMany) => serde_json::json!({"err": "too_many"}),
        Err(TodayError::Unavailable) => serde_json::json!({"err": "unavailable"}),
    }
}

#[tokio::test]
async fn shared_today_scenarios() {
    let file = load("attention-today/scenarios.json");
    for sc in file["scenarios"].as_array().unwrap() {
        let name = text(sc, "name");
        let sources: Vec<Arc<Source>> = sc["sources"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| {
                Arc::new(Source {
                    module: leak(text(s, "module")),
                    answer: Mutex::new(answer(&s["answer"])),
                })
            })
            .collect();
        let store = Arc::new(Snoozes::default());
        let clock = Arc::new(ManualClock::new(UnixMillis(
            text(sc, "clock_start_unix_ms").parse().unwrap(),
        )));
        let build = |sources: &[Arc<Source>]| {
            TodayService::new(
                sources
                    .iter()
                    .map(|s| s.clone() as Arc<dyn AttentionSource>)
                    .collect(),
                store.clone(),
                clock.clone(),
            )
        };
        let mut svc = build(&sources);
        for step in sc["steps"].as_array().unwrap() {
            let op = text(step, "op");
            match op {
                "overview" => {
                    let view = svc.overview(&ws(text(step, "ws"))).await.unwrap();
                    let want = &step["expect"];
                    assert_eq!(keys(&view.items), strings(&want["items"]), "{name}: items");
                    assert_eq!(
                        keys(&view.snoozed),
                        strings(&want["snoozed"]),
                        "{name}: snoozed"
                    );
                    if let Some(reports) = want["sources"].as_array() {
                        let got: Vec<(String, &str)> = view
                            .sources
                            .iter()
                            .map(|r| {
                                (
                                    r.module.to_owned(),
                                    if r.state == SourceState::Ok {
                                        "ok"
                                    } else {
                                        "unavailable"
                                    },
                                )
                            })
                            .collect();
                        let wanted: Vec<(String, &str)> = reports
                            .iter()
                            .map(|r| {
                                (
                                    text(r, "module").to_owned(),
                                    if text(r, "state") == "ok" {
                                        "ok"
                                    } else {
                                        "unavailable"
                                    },
                                )
                            })
                            .collect();
                        assert_eq!(got, wanted, "{name}: sources");
                    }
                    if let Some(map) = want["observed_at"].as_object() {
                        for (key, at) in map {
                            let found = view
                                .items
                                .iter()
                                .chain(&view.snoozed)
                                .find(|i| &i.key == key)
                                .unwrap();
                            assert_eq!(
                                found.observed_at.map(|o| o.as_i64().to_string()).as_deref(),
                                at.as_str(),
                                "{name}: observed_at of {key}"
                            );
                        }
                    }
                }
                "snooze" => assert_eq!(
                    outcome(svc.snooze(&ws(text(step, "ws")), text(step, "key")).await),
                    step["expect"],
                    "{name}: snooze {}",
                    text(step, "key")
                ),
                "unsnooze" => assert_eq!(
                    outcome(svc.unsnooze(&ws(text(step, "ws")), text(step, "key")).await),
                    step["expect"],
                    "{name}: unsnooze {}",
                    text(step, "key")
                ),
                "snooze_range" => {
                    for i in step["from"].as_u64().unwrap()..step["to"].as_u64().unwrap() {
                        let key = format!("{}{i}", text(step, "key_prefix"));
                        assert_eq!(
                            outcome(svc.snooze(&ws(text(step, "ws")), &key).await),
                            step["expect"],
                            "{name}: {key}"
                        );
                    }
                }
                "set_source" => {
                    let s = sources
                        .iter()
                        .find(|s| s.module == text(step, "module"))
                        .unwrap();
                    *s.answer.lock().unwrap() = answer(&step["answer"]);
                }
                "restart" => svc = build(&sources),
                other => panic!("{name}: unknown op {other}"),
            }
        }
    }
}
