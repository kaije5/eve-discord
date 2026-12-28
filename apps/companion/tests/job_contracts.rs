//! The frozen job messages under `contracts/messages`: every production job type decodes from its
//! shared example through the real `JobEnvelope::decode`, writes the same payload back, and
//! matches the registry's schema version and queue. The Go suite validates the same files against
//! the JSON schemas and scans the Rust sources for job types missing from the registry.

#![allow(clippy::expect_used, clippy::unwrap_used)]

use std::path::PathBuf;

use companion::colonies_job::ColoniesReminderTick;
use companion::contracts_job::ContractsReminderTick;
use companion::industry_job::{IndustryCostRefresh, IndustryRecipeCheck};
use companion::retention::RunRetention;
use companion::sampler::SampleMonitoring;
use grants::{GrantSyncJob, RotateKeysJob};
use kernel::{Job, JobEnvelope, MarketBaselineUpdated, MarketSnapshotUpdated};
use market_alerts::{EvaluateMarketAlerts, SendNotification};
use market_data::{FetchMarketHistory, FetchMarketOrders, SyncStaticData};
use serde_json::Value;

fn messages() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../contracts/messages")
}

fn read(rel: &str) -> Value {
    let raw =
        std::fs::read_to_string(messages().join(rel)).unwrap_or_else(|e| panic!("{rel}: {e}"));
    serde_json::from_str(&raw).unwrap_or_else(|e| panic!("{rel}: {e}"))
}

fn entry(registry: &Value, job_type: &str) -> Value {
    registry["jobs"]
        .as_array()
        .expect("jobs")
        .iter()
        .find(|j| j["job_type"] == job_type)
        .unwrap_or_else(|| panic!("{job_type} is not in contracts/messages/registry.json"))
        .clone()
}

fn check<J: Job + std::fmt::Debug>(registry: &Value, seen: &mut Vec<&'static str>) {
    let e = entry(registry, J::JOB_TYPE);
    assert_eq!(
        e["schema_version"].as_u64(),
        Some(u64::from(J::SCHEMA_VERSION)),
        "{} schema_version",
        J::JOB_TYPE
    );
    assert_eq!(
        e["min_schema_version"].as_u64(),
        Some(u64::from(J::MIN_SCHEMA_VERSION)),
        "{} min_schema_version",
        J::JOB_TYPE
    );
    assert_eq!(
        e["queue"].as_str(),
        Some(format!("{:?}", J::QUEUE).as_str()),
        "{} queue",
        J::JOB_TYPE
    );
    let example = read(e["example"].as_str().expect("example path"));
    let envelope: JobEnvelope = serde_json::from_value(example.clone())
        .unwrap_or_else(|e| panic!("{} envelope: {e}", J::JOB_TYPE));
    let job: J = envelope
        .decode()
        .unwrap_or_else(|e| panic!("{} payload: {e}", J::JOB_TYPE));
    assert_eq!(
        serde_json::to_value(&job).expect("serialize"),
        example["payload"],
        "{} writes a different payload than the example",
        J::JOB_TYPE
    );
    // The whole envelope round-trips as well.
    assert_eq!(serde_json::to_value(&envelope).expect("envelope"), example);
    seen.push(J::JOB_TYPE);
}

#[test]
fn every_registered_job_decodes_from_its_shared_example() {
    let registry = read("registry.json");
    let mut seen = Vec::new();
    check::<RotateKeysJob>(&registry, &mut seen);
    check::<GrantSyncJob>(&registry, &mut seen);
    check::<EvaluateMarketAlerts>(&registry, &mut seen);
    check::<SendNotification>(&registry, &mut seen);
    check::<SyncStaticData>(&registry, &mut seen);
    check::<FetchMarketOrders>(&registry, &mut seen);
    check::<FetchMarketHistory>(&registry, &mut seen);
    check::<SampleMonitoring>(&registry, &mut seen);
    check::<ContractsReminderTick>(&registry, &mut seen);
    check::<ColoniesReminderTick>(&registry, &mut seen);
    check::<IndustryRecipeCheck>(&registry, &mut seen);
    check::<IndustryCostRefresh>(&registry, &mut seen);
    check::<RunRetention>(&registry, &mut seen);
    check::<MarketSnapshotUpdated>(&registry, &mut seen);
    check::<MarketBaselineUpdated>(&registry, &mut seen);
    let mut registered: Vec<&str> = registry["jobs"]
        .as_array()
        .expect("jobs")
        .iter()
        .map(|j| j["job_type"].as_str().expect("job_type"))
        .collect();
    registered.sort_unstable();
    seen.sort_unstable();
    assert_eq!(
        seen, registered,
        "the registry and this test list different job types"
    );
}

#[test]
fn a_newer_schema_version_is_refused_by_the_real_decoder() {
    let registry = read("registry.json");
    let mut example = read(
        entry(&registry, "SendNotification")["example"]
            .as_str()
            .expect("path"),
    );
    example["schema_version"] = Value::from(2);
    let envelope: JobEnvelope = serde_json::from_value(example).expect("envelope");
    assert!(envelope.decode::<SendNotification>().is_err());
}
