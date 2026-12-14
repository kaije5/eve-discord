#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::io::Write;
use std::sync::{Arc, Mutex};

use observability::{init_tracing, parse_level, subscriber_with_writer, InitError, LogFormat};
use tracing_subscriber::fmt::MakeWriter;

#[derive(Clone, Default)]
struct Capture(Arc<Mutex<Vec<u8>>>);

impl Write for Capture {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(buf);
        Ok(buf.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

impl<'a> MakeWriter<'a> for Capture {
    type Writer = Capture;
    fn make_writer(&'a self) -> Self::Writer {
        self.clone()
    }
}

impl Capture {
    fn text(&self) -> String {
        String::from_utf8(self.0.lock().unwrap().clone()).unwrap()
    }
}

#[test]
fn parse_level_accepts_standard_levels_case_insensitively() {
    assert_eq!(parse_level("trace").unwrap(), tracing::Level::TRACE);
    assert_eq!(parse_level("DEBUG").unwrap(), tracing::Level::DEBUG);
    assert_eq!(parse_level("Info").unwrap(), tracing::Level::INFO);
    assert_eq!(parse_level("warn").unwrap(), tracing::Level::WARN);
    assert_eq!(parse_level("ERROR").unwrap(), tracing::Level::ERROR);
}

#[test]
fn parse_level_rejects_unknown_and_names_the_value() {
    let err = parse_level("loud").unwrap_err();
    assert!(matches!(err, InitError::InvalidLevel { .. }));
    assert!(err.to_string().contains("loud"));
    assert!(parse_level("").is_err());
}

#[test]
fn json_format_emits_one_json_object_per_event_with_level_message_and_target() {
    let capture = Capture::default();
    let subscriber = subscriber_with_writer("info", LogFormat::Json, capture.clone()).unwrap();
    tracing::subscriber::with_default(subscriber, || {
        tracing::info!(job_id = "j-1", "hello world");
        tracing::debug!("filtered out by the info level");
    });
    let text = capture.text();
    let lines: Vec<&str> = text.lines().collect();
    assert_eq!(lines.len(), 1, "debug event must be filtered: {text}");
    let v: serde_json::Value = serde_json::from_str(lines[0]).unwrap();
    assert_eq!(v["level"], "INFO");
    assert_eq!(v["fields"]["message"], "hello world");
    assert_eq!(v["fields"]["job_id"], "j-1");
    assert!(v["target"].is_string());
}

#[test]
fn pretty_format_is_not_json() {
    let capture = Capture::default();
    let subscriber = subscriber_with_writer("info", LogFormat::Pretty, capture.clone()).unwrap();
    tracing::subscriber::with_default(subscriber, || tracing::info!("plain"));
    let text = capture.text();
    assert!(text.contains("plain"));
    assert!(serde_json::from_str::<serde_json::Value>(text.lines().next().unwrap()).is_err());
}

#[test]
fn init_twice_returns_error_not_panic() {
    init_tracing("info", LogFormat::Json).unwrap();
    let second = init_tracing("info", LogFormat::Json);
    assert!(matches!(second, Err(InitError::AlreadyInitialized)));
}
