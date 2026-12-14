use serde::{Deserialize, Serialize};
use uuid::Uuid;

/// A versioned domain event published through `kernel` types only.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct DomainEvent {
    pub event_type: String,
    pub schema_version: u16,
    pub idempotency_key: String,
    pub correlation_id: Uuid,
    pub payload: serde_json::Value,
}
