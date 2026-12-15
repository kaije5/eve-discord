use std::time::Duration;

/// Error categories from the master prompt §23. Every failure a worker reports carries one.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ErrorCategory {
    Validation,
    Authentication,
    Authorization,
    Configuration,
    TransientInfra,
    PermanentInfra,
    RateLimited,
    UpstreamProtocol,
    MissingData,
    StaleData,
}

/// How the job system treats a failure.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RetryClass {
    Transient,
    RateLimited { retry_after: Option<Duration> },
    Permanent,
}

impl ErrorCategory {
    #[must_use]
    pub fn retry_class(self, retry_after: Option<Duration>) -> RetryClass {
        match self {
            Self::TransientInfra | Self::StaleData => RetryClass::Transient,
            Self::RateLimited => RetryClass::RateLimited { retry_after },
            Self::Validation
            | Self::Authentication
            | Self::Authorization
            | Self::Configuration
            | Self::PermanentInfra
            | Self::UpstreamProtocol
            | Self::MissingData => RetryClass::Permanent,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn retry_class_mapping_is_total() {
        use ErrorCategory::*;
        let wait = Some(Duration::from_secs(3));
        for c in [
            Validation,
            Authentication,
            Authorization,
            Configuration,
            PermanentInfra,
            UpstreamProtocol,
            MissingData,
        ] {
            assert_eq!(c.retry_class(wait), RetryClass::Permanent, "{c:?}");
        }
        for c in [TransientInfra, StaleData] {
            assert_eq!(c.retry_class(wait), RetryClass::Transient, "{c:?}");
        }
        assert_eq!(
            RateLimited.retry_class(wait),
            RetryClass::RateLimited { retry_after: wait }
        );
    }
}
