#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]
use serde_json::Value;

/// Reads `contracts/cases/<rel>`.
pub fn load(rel: &str) -> Value {
    let path = format!("{}/../cases/{rel}", env!("CARGO_MANIFEST_DIR"));
    serde_json::from_str(&std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("{path}: {e}")))
        .unwrap()
}

pub fn text<'a>(v: &'a Value, key: &str) -> &'a str {
    v[key]
        .as_str()
        .unwrap_or_else(|| panic!("{key} is not text in {v}"))
}

pub fn u64_of(v: &Value, key: &str) -> u64 {
    v[key]
        .as_u64()
        .unwrap_or_else(|| panic!("{key} is not a u64 in {v}"))
}

pub fn ms(v: &Value, key: &str) -> i64 {
    text(v, key).parse().unwrap()
}
