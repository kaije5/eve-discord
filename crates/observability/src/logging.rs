//! Structured logging setup.

use tracing::Level;
use tracing_subscriber::fmt::MakeWriter;

/// Output format for log events.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LogFormat {
    /// One JSON object per event, for production.
    Json,
    /// Human-readable lines, for development.
    Pretty,
}

/// Errors from logging setup.
#[derive(Debug, thiserror::Error)]
pub enum InitError {
    /// The configured level is not one of trace, debug, info, warn, error.
    #[error("invalid log level `{value}`: expected one of trace, debug, info, warn, error")]
    InvalidLevel {
        /// The rejected input.
        value: String,
    },
    /// A global subscriber is already installed.
    #[error("tracing is already initialized")]
    AlreadyInitialized,
}

/// Parses a level name, case-insensitively.
pub fn parse_level(level: &str) -> Result<Level, InitError> {
    match level.trim().to_ascii_lowercase().as_str() {
        "trace" => Ok(Level::TRACE),
        "debug" => Ok(Level::DEBUG),
        "info" => Ok(Level::INFO),
        "warn" => Ok(Level::WARN),
        "error" => Ok(Level::ERROR),
        _ => Err(InitError::InvalidLevel {
            value: level.to_owned(),
        }),
    }
}

/// Builds a subscriber that writes to `writer`. Used by [`init_tracing`] and by tests.
pub fn subscriber_with_writer<W>(
    level: &str,
    format: LogFormat,
    writer: W,
) -> Result<Box<dyn tracing::Subscriber + Send + Sync>, InitError>
where
    W: for<'a> MakeWriter<'a> + Send + Sync + 'static,
{
    let level = parse_level(level)?;
    let builder = tracing_subscriber::fmt()
        .with_max_level(level)
        .with_writer(writer);
    Ok(match format {
        LogFormat::Json => Box::new(builder.json().finish()),
        LogFormat::Pretty => Box::new(builder.finish()),
    })
}

/// Installs the global subscriber, writing to standard error.
pub fn init_tracing(level: &str, format: LogFormat) -> Result<(), InitError> {
    let subscriber = subscriber_with_writer(level, format, std::io::stderr)?;
    tracing::subscriber::set_global_default(subscriber).map_err(|_| InitError::AlreadyInitialized)
}
