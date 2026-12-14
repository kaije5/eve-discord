use std::ops::RangeInclusive;

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use thiserror::Error;
use uuid::Uuid;

use crate::{Queue, UnixMillis};

/// A typed job payload. `SCHEMA_VERSION` is the version this build writes;
/// `MIN_SCHEMA_VERSION` is the oldest envelope it still reads.
pub trait Job: Serialize + DeserializeOwned + Send + 'static {
    const JOB_TYPE: &'static str;
    const SCHEMA_VERSION: u16;
    const MIN_SCHEMA_VERSION: u16 = Self::SCHEMA_VERSION;
    const QUEUE: Queue;
}

/// The serializable wrapper every queued job travels in (master prompt §11.8).
/// Unknown fields are ignored so older consumers tolerate additions.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct JobEnvelope {
    pub job_id: Uuid,
    pub job_type: String,
    pub schema_version: u16,
    pub created_at: UnixMillis,
    pub scheduled_for: UnixMillis,
    pub attempt: u32,
    pub correlation_id: Uuid,
    pub idempotency_key: String,
    pub payload: serde_json::Value,
}

#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum DecodeError {
    #[error("envelope holds a different job type")]
    WrongType,
    #[error("unsupported schema version {got}; supported {supported:?}")]
    UnsupportedSchema {
        got: u16,
        supported: RangeInclusive<u16>,
    },
    #[error("invalid payload: {0}")]
    Payload(String),
}

impl JobEnvelope {
    pub fn new<J: Job>(
        job: &J,
        idempotency_key: impl Into<String>,
        correlation_id: Uuid,
        now: UnixMillis,
        scheduled_for: UnixMillis,
    ) -> Result<JobEnvelope, serde_json::Error> {
        Ok(JobEnvelope {
            job_id: Uuid::new_v4(),
            job_type: J::JOB_TYPE.to_owned(),
            schema_version: J::SCHEMA_VERSION,
            created_at: now,
            scheduled_for,
            attempt: 0,
            correlation_id,
            idempotency_key: idempotency_key.into(),
            payload: serde_json::to_value(job)?,
        })
    }

    /// Checks type, then schema range, then payload.
    pub fn decode<J: Job>(&self) -> Result<J, DecodeError> {
        if self.job_type != J::JOB_TYPE {
            return Err(DecodeError::WrongType);
        }
        let supported = J::MIN_SCHEMA_VERSION..=J::SCHEMA_VERSION;
        if !supported.contains(&self.schema_version) {
            return Err(DecodeError::UnsupportedSchema {
                got: self.schema_version,
                supported,
            });
        }
        serde_json::from_value(self.payload.clone())
            .map_err(|e| DecodeError::Payload(e.to_string()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Queue, UnixMillis};
    use serde::{Deserialize, Serialize};
    use uuid::Uuid;

    #[derive(Debug, PartialEq, Serialize, Deserialize)]
    struct Echo {
        text: String,
        #[serde(default)]
        extra: u32,
    }

    impl Job for Echo {
        const JOB_TYPE: &'static str = "Echo";
        const SCHEMA_VERSION: u16 = 2;
        const MIN_SCHEMA_VERSION: u16 = 1;
        const QUEUE: Queue = Queue::Maintenance;
    }

    #[derive(Debug, Serialize, Deserialize)]
    struct Other;
    impl Job for Other {
        const JOB_TYPE: &'static str = "Other";
        const SCHEMA_VERSION: u16 = 1;
        const QUEUE: Queue = Queue::Maintenance;
    }

    fn envelope() -> JobEnvelope {
        JobEnvelope::new(
            &Echo {
                text: "hi".into(),
                extra: 7,
            },
            "key-1",
            Uuid::new_v4(),
            UnixMillis(1_000),
            UnixMillis(2_000),
        )
        .unwrap()
    }

    #[test]
    fn envelope_json_round_trip() {
        let e = envelope();
        assert_eq!(e.attempt, 0);
        assert_eq!(e.schema_version, 2);
        let json = serde_json::to_string(&e).unwrap();
        let back: JobEnvelope = serde_json::from_str(&json).unwrap();
        assert_eq!(back, e);
        assert_eq!(
            back.decode::<Echo>().unwrap(),
            Echo {
                text: "hi".into(),
                extra: 7
            }
        );
    }

    #[test]
    fn decode_rejects_wrong_job_type() {
        assert_eq!(
            envelope().decode::<Other>().unwrap_err(),
            DecodeError::WrongType
        );
    }

    #[test]
    fn decode_rejects_newer_schema() {
        let mut e = envelope();
        e.schema_version = 3;
        assert_eq!(
            e.decode::<Echo>().unwrap_err(),
            DecodeError::UnsupportedSchema {
                got: 3,
                supported: 1..=2
            }
        );
    }

    #[test]
    fn decode_accepts_older_schema_within_min() {
        let mut e = envelope();
        e.schema_version = 1;
        e.payload = serde_json::json!({"text": "old"});
        assert_eq!(
            e.decode::<Echo>().unwrap(),
            Echo {
                text: "old".into(),
                extra: 0
            }
        );
        e.schema_version = 0;
        assert!(matches!(
            e.decode::<Echo>(),
            Err(DecodeError::UnsupportedSchema { .. })
        ));
    }

    #[test]
    fn envelope_ignores_unknown_fields() {
        let mut v = serde_json::to_value(envelope()).unwrap();
        v["added_later"] = serde_json::json!(true);
        let e: JobEnvelope = serde_json::from_value(v).unwrap();
        assert_eq!(e.job_type, "Echo");
    }

    #[test]
    fn bad_payload_is_a_payload_error() {
        let mut e = envelope();
        e.payload = serde_json::json!({"text": 5});
        assert!(matches!(e.decode::<Echo>(), Err(DecodeError::Payload(_))));
    }
}
