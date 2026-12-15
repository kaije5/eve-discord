# Event model

Authoritative source for domain events, the job envelope and schema versioning.

Status: job envelope and outbox implemented in Phase 2. Module domain events arrive with the modules.

## Job envelope
Every queued job is a `kernel::JobEnvelope` serialized as JSON in the stream field `data`:

| Field | Meaning |
|---|---|
| `job_id` | Unique per envelope; a retry keeps it and raises `attempt` |
| `job_type`, `schema_version` | Select the handler and the payload version |
| `created_at`, `scheduled_for` | UTC unix milliseconds |
| `attempt` | Attempts already made (0 for the first run) |
| `correlation_id` | Follows one logical operation across jobs and logs |
| `idempotency_key` | The duplicate guard; one success per key |
| `payload` | The typed job body |

## Schema evolution
A handler declares the range `MIN_SCHEMA_VERSION..=SCHEMA_VERSION`. Add optional fields with `#[serde(default)]` and keep the minimum version until old envelopes drain. Unknown envelope fields are ignored. An envelope outside the range is dead-lettered as `unsupported_schema`.

## Outbox
Producers call `platform_storage::outbox::enqueue` inside the transaction that writes their result. A row holds the target queue and the finished envelope, so the producer decides the event-to-job mapping at write time. A second row for the same queue and idempotency key is ignored. The dispatcher publishes rows, then marks them published; a crash between the two publishes twice, and consumers tolerate that ([ADR 0007](../adr/0007-transactional-outbox.md)).

## Domain events
`kernel::DomainEvent` is the versioned event type shared between modules. Modules publish events only as outbox rows and never call each other. Market events are typed jobs on `jobs:alerts:evaluate`:
| Job | Producer | Idempotency key | Consumer |
|---|---|---|---|
| `MarketSnapshotUpdated { region_id, type_id, observed_at }` | market-data orders collector, with the snapshot | per snapshot | market-alerts evaluation |
| `MarketBaselineUpdated { region_id, type_id, utc_day }` | market-data history collector | per market and UTC day | market-alerts evaluation |
| `EvaluateMarketAlerts { region_id, type_id }` | market-alerts create and resume, with the alert change | `alert-created:<id>`, `alert-resumed:<id>:<version>` | market-alerts evaluation |
All three only trigger an evaluation of the market's current data, so duplicates and reordering are harmless ([alert engine](alert-engine.md)).

## Notification jobs

`SendNotification { event_id, attempt }` version 1 runs on `jobs:notifications`. The idempotency key is `market-dm:<event_id>:<attempt>`. The original evaluation correlation id follows each retry. Only the worker reads the recipient and market details from SQLite. See [notification delivery](notification-delivery.md).
