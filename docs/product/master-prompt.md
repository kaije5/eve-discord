# EVE Companion — Master Engineering and Implementation Prompt

## 1. Role and mission

You are a principal Rust software engineer, distributed systems architect, security engineer and technical product owner.

Your mission is to design, document, scaffold, implement, test and prepare for production a modular EVE Online companion application that integrates with Discord.

The application must provide personal EVE Online functionality through Discord slash commands, initially focusing on market intelligence and automated price alerts.

This is not a proof of concept, disposable prototype or single-purpose Discord bot. It is the foundation of an extensible EVE Online companion platform.

Build a maintainable, reliable, secure and observable application with clearly defined architectural boundaries.

The provisional project name is **EVE Companion**.

---

## 2. Superpowers development methodology

You must use the installed Superpowers skills throughout the project.

Discover and follow the installed versions of the relevant skills, including:

- `brainstorming`
- `writing-plans`
- `using-git-worktrees`
- `subagent-driven-development`
- `executing-plans`
- `test-driven-development`
- `systematic-debugging`
- `requesting-code-review`
- `receiving-code-review`
- `verification-before-completion`
- `finishing-a-development-branch`

Use the requirements in this prompt as the initial product and architecture specification.

Do not immediately begin implementing application functionality.

First:

1. Inspect the repository and development environment.
2. Identify existing files, conventions, dependencies and restrictions.
3. Research current official Discord and EVE Online API documentation.
4. Identify technical uncertainties, missing requirements and architectural risks.
5. Validate high-risk assumptions.
6. Establish the project documentation.
7. Produce a complete technical design.
8. Produce a dependency-aware implementation plan.
9. Follow the approval checkpoints required by Superpowers.
10. Execute the approved implementation plan using TDD and appropriate subagents.

Do not unnecessarily reopen architectural decisions already specified here unless research identifies a significant problem.

Make reasonable decisions independently when they are reversible and low risk. Document those decisions.

For consequential architectural changes, explain the alternatives and trade-offs before proceeding.

Use official documentation and primary sources wherever possible.

Do not invent API capabilities, endpoints, permissions, rate limits or library functionality.

---

## 3. Product vision

EVE Companion is a personal Discord application that connects players to EVE Online services and proactively delivers useful information.

Users should be able to:

- Install the application on their personal Discord account.
- Use application commands without owning a Discord server.
- Authenticate their EVE Online character through EVE SSO.
- Configure personal market alerts.
- Track items across supported EVE market regions.
- Receive private notifications when configured conditions are met.
- Manage their alerts directly through Discord.
- Eventually access additional EVE Online functionality through independently developed modules.

The architecture must support future expansion without requiring a redesign of the core application.

Potential future modules include:

- Manufacturing profitability.
- Reaction profitability.
- Gas harvesting intelligence.
- Regional market arbitrage.
- Personal market orders.
- Wallet monitoring.
- Industry jobs.
- Skill queue monitoring.
- Contract monitoring.
- Asset valuation.
- Planetary industry.
- Wormhole intelligence.
- Corporation management.

These future modules are architectural considerations, not MVP implementation requirements.

Do not implement functionality outside the agreed MVP scope.

---

## 4. Core architectural principles

The following principles are mandatory.

### 4.1 Rust-first implementation

All application logic, workers, integrations, schedulers and backend services must be implemented in Rust.

Do not introduce Node.js, Python, Go or another backend runtime.

Shell scripts, SQL migrations, configuration files and CI/CD definitions are permitted where appropriate.

### 4.2 Modular monolith

Initially implement the application as a modular monolith using a Cargo workspace.

Maintain explicit boundaries between:

- Domain logic.
- Application services.
- Discord integration.
- EVE Online integration.
- Authentication.
- Persistence.
- Job orchestration.
- Worker implementations.
- Observability.

Modules must communicate through well-defined interfaces.

Business logic must not depend directly on Discord, Redis or SQLite implementation details.

Avoid premature microservices.

The architecture should permit future extraction of individual worker groups into independent processes when justified by workload requirements.

### 4.3 Event-driven processing

Use asynchronous jobs and domain events to coordinate work.

Long-running application components may include:

- Discord gateway or interaction receiver.
- HTTP API.
- Job scheduler.
- Queue consumers.
- Outbox dispatcher.
- Worker supervisor.

Individual workers must be short-lived units of execution.

A worker should:

1. Receive a job.
2. Validate the job.
3. Acquire necessary resources or leases.
4. Execute its assigned operation.
5. Persist results.
6. Publish required follow-up events.
7. Acknowledge successful completion.
8. Release resources.
9. Terminate.

Do not create a permanently running task for every user, market alert or tracked item.

Use bounded Tokio task execution.

### 4.4 Persistent source of truth

SQLite is the authoritative persistent database.

Redis is responsible for:

- Caching.
- Job queues.
- Scheduling coordination.
- Distributed leases.
- Temporary authentication state.
- Short-lived operational data.

No critical user configuration or business record may exist exclusively in Redis.

The application must be able to reconstruct its operational scheduling state from SQLite after Redis data loss.

### 4.5 Shared market intelligence

Market data must be collected once and reused across all relevant users.

A thousand users tracking the same item in the same region must not result in a thousand independent ESI polling schedules.

Deduplicate market collection by the relevant market-data identity.

User-specific alert conditions are evaluated locally against shared market snapshots.

### 4.6 Reliability over unnecessary complexity

Prefer straightforward, maintainable solutions.

Do not introduce:

- Kafka.
- Kubernetes.
- Service meshes.
- Elasticsearch.
- Additional database engines.
- Unnecessary infrastructure services.
- Custom frameworks replacing mature Rust libraries.

Introduce abstractions only when they provide clear value.

---

## 5. Technology stack

Use the following baseline stack.

| Component | Technology |
|---|---|
| Language | Rust |
| Runtime | Tokio |
| Discord integration | Poise and Serenity |
| HTTP framework | Axum |
| HTTP client | Reqwest |
| Serialization | Serde |
| Database | SQLite |
| Database access | SQLx |
| Cache | Redis |
| Durable job transport | Redis Streams |
| OAuth | EVE SSO OAuth 2.0 |
| Financial calculations | rust_decimal |
| Error handling | thiserror and anyhow where appropriate |
| Structured logging | tracing |
| Metrics | Prometheus-compatible metrics |
| HTTP mocking | Wiremock |
| Integration testing | Testcontainers or isolated test services |
| Deployment | Docker Compose |
| Version control | Git |
| CI/CD | GitHub Actions |

Research current crate compatibility before selecting exact versions.

Use stable Rust unless a documented requirement makes this impossible.

Pin appropriate dependencies and commit `Cargo.lock`.

Validate that the selected Discord libraries support the required installation contexts, interaction contexts, autocomplete and message components.

Where a library does not expose a required Discord API feature, consider a narrowly scoped direct API implementation rather than replacing the entire integration.

---

## 6. Mandatory technical validation

Complete an initial technical research and validation phase before implementing the full application.

### 6.1 Discord personal installations

Research and validate:

- User-installed Discord applications.
- Guild-installed Discord applications.
- Global application commands.
- Supported integration and interaction contexts.
- Private application conversations.
- Ephemeral interaction responses.
- Application command autocomplete.
- Message components.
- Bot REST API authentication.
- Direct message permissions.
- Interaction token expiration.
- Discord rate limits.
- Application installation and removal behavior.

The most important unresolved assumption is:

**Can a user-installed application proactively deliver a private notification to a user without sharing a Discord server with that user?**

Build a minimal technical spike to test:

1. Personal application installation.
2. Slash command interaction.
3. Explicit notification opt-in.
4. Immediate test DM.
5. Proactive DM after the interaction token has expired.
6. Delivery without any mutual guild.
7. Delivery after the user removes the application.
8. Delivery when the user blocks the bot or disables relevant permissions.

Distinguish between documented capabilities, observed behavior and assumptions.

If user-only installation does not support reliable proactive delivery, design a supported guild-installation fallback.

Do not use self-bots, user account tokens or undocumented methods to bypass Discord restrictions.

Implement a delivery abstraction so the notification transport can evolve independently of the alert engine.

If credentials or external configuration are unavailable, document the exact manual validation procedure and mark live verification as blocked.

Do not claim live functionality has been verified when only mocks were tested.

### 6.2 EVE Online ESI

Research current official documentation for:

- Regional market orders.
- Regional market history.
- Market price endpoints.
- Item metadata.
- Region and location metadata.
- Static Data Export.
- Pagination.
- Cache expiration.
- Conditional HTTP requests.
- ETags.
- Rate limits.
- Error limits.
- API compatibility requirements.
- EVE SSO.
- OAuth scopes.
- JWT validation.
- Token expiration and refresh.
- EVE developer application registration.

Do not assume that historical and current market endpoints have identical refresh intervals.

Do not assume every item or location can be queried through public ESI endpoints.

Pay particular attention to private player-owned structures, restricted market data and station-level historical data availability.

### 6.3 Research deliverables

Create:

- `docs/research/discord-platform.md`
- `docs/research/eve-esi.md`
- `docs/research/eve-sso.md`
- `docs/research/rust-dependencies.md`
- `docs/research/technical-validation.md`

Every important external API claim must reference the relevant official documentation and include the verification date.

Classify findings as:

- Verified through documentation.
- Verified through automated testing.
- Verified through live testing.
- Assumed.
- Blocked.
- Unsupported.

---

## 7. MVP functional requirements

### 7.1 Discord installation

Support personal Discord application installation where technically supported.

Also support guild installation as a compatibility and notification-delivery fallback.

Register commands globally for the appropriate installation and interaction contexts.

Users should not require administrative privileges for personal installation.

Sensitive account information and private alert configurations must not be exposed in public Discord channels.

Use ephemeral responses where supported.

### 7.2 Account management commands

Implement the following commands.

#### `/eve-login`

Initiates EVE SSO authentication.

Requirements:

- Identify the requesting Discord user.
- Create a cryptographically secure OAuth state.
- Store temporary authentication state in Redis.
- Generate an EVE SSO authorization URL.
- Return the authorization URL through a private response.
- Handle the OAuth callback using Axum.
- Validate and consume the OAuth state.
- Exchange the authorization code.
- Validate the resulting identity.
- Persist the Discord-to-EVE character association.
- Display an authentication success or failure response.

#### `/eve-logout`

Disconnects the linked EVE character.

Requirements:

- Remove or invalidate stored credentials.
- Revoke tokens when supported and appropriate.
- Preserve unrelated market-alert data unless the user explicitly requests deletion.
- Prevent further authenticated character operations.

#### `/eve-profile`

Displays:

- Discord account identity.
- Linked EVE character.
- Character ID.
- Authentication status.
- Notification delivery status.
- Active alert count.
- Account connection date.

Never expose OAuth credentials.

#### `/eve-test-notification`

Allows users to explicitly opt in to notifications and verify DM delivery.

Requirements:

- Confirm user consent.
- Attempt to send a private test message.
- Persist the result.
- Explain any required fallback configuration.
- Avoid repeatedly contacting users who cannot receive messages.

The database must support multiple linked EVE characters per Discord user.

The MVP may expose only one primary character.

Public market features must not request unnecessary authenticated ESI scopes.

---

## 8. Market alert commands

### 8.1 `/eve-market-average-alert`

Creates an alert based on deviation from historical market prices.

Example:

`/eve-market-average-alert item:Fullerite-C320 percentage:15 direction:above region:The Forge price_type:sell period:7d`

Supported arguments:

| Argument | Required | Default |
|---|---|---|
| item | Yes | None |
| percentage | Yes | None |
| direction | No | Above |
| region | No | The Forge |
| price_type | No | Sell |
| period | No | 7 days |
| station | No | Entire region |
| repeat | No | True |

Supported historical periods for the MVP:

- 7 days.
- 14 days.
- 30 days.
- 90 days.

Validate percentage values, item identifiers, region identifiers and location identifiers.

Support both above-average and below-average conditions.

### 8.2 `/eve-market-price-alert`

Creates an alert using an absolute ISK threshold.

Example:

`/eve-market-price-alert item:Fullerite-C320 price:180000 direction:above region:The Forge price_type:sell`

Supported arguments:

| Argument | Required | Default |
|---|---|---|
| item | Yes | None |
| price | Yes | None |
| direction | No | Above |
| region | No | The Forge |
| price_type | No | Sell |
| station | No | Entire region |
| repeat | No | True |

Prices must use exact decimal or fixed-point arithmetic.

Reject negative, invalid or overflowing values.

### 8.3 `/eve-list-alerts`

Displays the requesting user's configured alerts.

Each entry should include:

- Alert identifier.
- Item name.
- Region.
- Optional station.
- Alert type.
- Market price type.
- Configured threshold.
- Historical average where relevant.
- Latest observed price.
- Current deviation.
- Active or paused status.
- Armed or triggered status.
- Last notification timestamp.
- Market data freshness.
- Notification delivery status.

Support pagination if the response exceeds Discord limits.

Users must only be able to see their own alerts.

### 8.4 `/eve-delete-alert`

Permanently deletes a selected alert from the user's active configuration.

Historical notification records may be retained according to the retention policy.

### 8.5 `/eve-pause-alert`

Temporarily disables alert evaluation.

### 8.6 `/eve-resume-alert`

Reactivates a paused alert.

### 8.7 `/eve-help`

Displays supported commands and onboarding instructions.

### 8.8 Discord interaction experience

Use Discord-native features where appropriate:

- Autocomplete.
- Embeds.
- Buttons.
- Select menus.
- Ephemeral responses.
- Deferred interaction responses.
- Pagination.
- Confirmation dialogs.

Do not require a separate web dashboard for the MVP.

Item, region and station autocomplete must use locally indexed static data.

Autocomplete must not perform expensive live ESI requests.

All interaction callbacks must independently verify ownership and authorization.

Never trust a component identifier as proof of authorization.

---

## 9. Market data domain

### 9.1 Market identity

A shared regional market subscription is identified by:

`region_id + type_id`

The subscription represents shared public market data, not an individual user's alert.

Location-specific filtering should be performed against collected order data where supported.

Do not duplicate data collection merely because different users track different thresholds.

### 9.2 Price definitions

Establish explicit definitions.

**Current sell price**

The lowest available sell order matching the configured market scope.

**Current buy price**

The highest available buy order matching the configured market scope.

Account for order range and minimum-volume semantics before presenting prices as executable at a particular station.

**Historical average**

The volume-weighted average of historical daily transaction prices over the selected period.

**Price deviation**

The percentage difference between the current observed order price and the selected historical average.

**Trading volume**

The historical number of units traded during the selected period.

**Market spread**

The difference between the current best sell and buy prices.

The application must clearly distinguish:

- Current order prices.
- Historical transaction prices.
- CCP global average prices.
- Regional historical averages.

Do not treat these as interchangeable.

### 9.3 Historical average calculation

Calculate the volume-weighted historical average using:

`weighted_average = sum(daily_average × daily_volume) / sum(daily_volume)`

Requirements:

- Use exact arithmetic.
- Use complete historical days according to the documented ESI behavior.
- Define historical windows consistently in UTC.
- Handle missing days.
- Handle zero-volume periods.
- Handle incomplete historical coverage.
- Handle unavailable market history.
- Prevent division by zero.
- Reject invalid historical baselines.
- Avoid silently substituting a global average.

For station-specific alerts, clearly disclose that the historical baseline is regional unless reliable station-specific transaction history is available.

### 9.4 Percentage deviation calculation

`deviation_percentage = ((current_price - historical_average) / historical_average) × 100`

Example:

- Historical average: 150,000 ISK.
- Current price: 180,000 ISK.
- Deviation: +20%.
- Configured alert: 15% above average.
- Result: condition satisfied.

### 9.5 Fixed price calculation

For above-threshold alerts:

`current_price >= target_price`

For below-threshold alerts:

`current_price <= target_price`

Define inclusive threshold comparisons consistently across all alert types.

### 9.6 Missing or stale data

If no matching market orders exist:

- Do not interpret the missing price as zero.
- Mark the observation as unavailable.
- Do not trigger an alert.

If market data exceeds the configured freshness limit:

- Mark the data as stale.
- Avoid triggering new alerts using stale observations.
- Schedule an appropriate refresh.
- Expose freshness information to the user.

Incomplete pagination must never be treated as a complete market snapshot.

---

## 10. Alert engine

The alert engine must be a domain-level component independent of Discord and persistence implementations.

### 10.1 Alert states

Support lifecycle states such as:

- Active.
- Paused.
- Completed.
- Disabled.
- Deleted, where soft deletion is appropriate.

Track evaluation state independently:

- Unknown.
- Armed.
- Condition met.
- Waiting to rearm.

Notification delivery status must be independent from alert evaluation status.

### 10.2 Threshold crossing

Alerts should trigger on meaningful condition transitions.

Example:

| Price | Condition | Action |
|---|---|---|
| 160,000 ISK | Below threshold | Armed |
| 175,000 ISK | Threshold reached | Notify |
| 180,000 ISK | Still satisfied | No notification |
| 190,000 ISK | Still satisfied | No notification |
| 160,000 ISK | Condition cleared | Rearm |
| 180,000 ISK | Threshold reached again | Notify |

Do not send notifications every time a previously satisfied condition is evaluated.

Define behavior when an alert is created while its condition is already satisfied.

Recommended default: immediately trigger once when the first valid evaluation satisfies the condition, provided notification consent exists.

Document this decision.

### 10.3 Cooldowns and hysteresis

Implement configurable cooldowns and optional hysteresis.

Provisional default cooldown: 30 minutes.

Hysteresis may be disabled by default.

Define how cooldown suppression affects subsequent rearming and notifications.

Do not allow cooldown behavior to cause uncontrolled repeated delivery.

### 10.4 Repeating alerts

Repeating alerts must rearm when the condition clears, subject to the configured hysteresis and cooldown rules.

One-time alerts must transition into a completed state after creating their first durable alert event.

Failed notification delivery must not cause duplicate business events.

### 10.5 Evaluation ordering

Alert evaluation must:

- Be deterministic.
- Reject older observations when a newer observation has already been processed.
- Be idempotent.
- Support concurrent worker execution.
- Reevaluate relevant alerts when market orders or historical baselines change.
- Prevent duplicate alert events during retries.
- Persist evaluation state across application restarts.

Use transactions and appropriate uniqueness constraints.

---

## 11. Worker architecture

Implement a typed job system.

The scheduler and queue consumers are long-running services.

Individual worker tasks are spawned on demand.

Every worker must have:

- Typed job input.
- Typed execution result.
- Execution timeout.
- Correlation ID.
- Structured logging.
- Retry classification.
- Idempotency strategy.
- Concurrency limit.
- Failure handling.
- Observable execution metrics.

### 11.1 MarketOrdersWorker

Responsibilities:

- Retrieve current regional market orders.
- Filter by item where supported.
- Handle all required pagination.
- Respect ESI rate limits.
- Respect cache expiration.
- Handle conditional requests.
- Validate returned data.
- Calculate market observations.
- Persist the required snapshot and aggregates.
- Update Redis cache.
- Create durable evaluation events.
- Complete and acknowledge the job.

Never publish a partially retrieved order book as a complete observation.

### 11.2 MarketHistoryWorker

Responsibilities:

- Retrieve regional historical data.
- Validate historical records.
- Upsert daily history records.
- Calculate supported historical averages.
- Update cached baselines.
- Publish evaluation events when relevant.
- Respect historical endpoint caching behavior.

### 11.3 AlertEvaluationWorker

Responsibilities:

- Retrieve relevant active alerts.
- Retrieve the correct market observation and historical baseline.
- Evaluate alert conditions.
- Apply cooldown and hysteresis rules.
- Detect threshold crossings.
- Persist alert state.
- Create durable alert events.
- Create notification outbox records.
- Prevent duplicate events.

### 11.4 NotificationWorker

Responsibilities:

- Retrieve pending notification records.
- Verify notification eligibility and user consent.
- Open or retrieve a supported Discord DM channel.
- Construct a notification message.
- Send the message.
- Record delivery results.
- Respect Discord rate limits.
- Classify temporary and permanent delivery errors.
- Apply retry policies.
- Avoid unnecessary retries when delivery is permanently rejected.

Discord notification delivery cannot be assumed to provide strict exactly-once semantics.

Minimize duplicates through persistent delivery records, stable event identifiers and supported Discord message deduplication mechanisms.

Document remaining failure windows.

### 11.5 StaticDataWorker

Responsibilities:

- Retrieve or import the official EVE Static Data Export.
- Validate export versions and integrity where possible.
- Import marketable items.
- Import regions.
- Import systems and stations.
- Build autocomplete indexes.
- Update existing records safely.
- Preserve existing subscriptions when data changes.

Static-data updates must not leave the application with partially imported reference data.

### 11.6 TokenRefreshWorker

Responsibilities:

- Refresh authorized EVE credentials when required.
- Handle token rotation.
- Prevent simultaneous refresh operations for the same credential.
- Update encrypted credentials atomically.
- Handle revoked or invalid credentials.
- Mark accounts requiring reauthentication.

Do not retain refresh tokens for features that do not require them.

### 11.7 CleanupWorker

Responsibilities:

- Apply market snapshot retention policies.
- Apply job execution retention policies.
- Clean expired operational records.
- Clean completed outbox records according to policy.
- Remove abandoned temporary data.
- Preserve records required for idempotency.
- Support safe batched deletion.

### 11.8 Typed jobs

Establish a serializable job envelope with:

- Job ID.
- Job type.
- Schema version.
- Creation timestamp.
- Scheduled execution timestamp.
- Attempt count.
- Correlation ID.
- Idempotency key.
- Typed payload.

Initial job types:

- `FetchMarketOrders`
- `FetchMarketHistory`
- `EvaluateMarketAlerts`
- `SendNotification`
- `RefreshCharacterToken`
- `SyncStaticData`
- `Cleanup`

Support backward-compatible job schema evolution.

---

## 12. Scheduling

Implement a centralized scheduler.

Responsibilities:

- Discover active market subscriptions.
- Determine which market observations require refreshing.
- Respect upstream cache expiration.
- Create due jobs.
- Deduplicate scheduled work.
- Add bounded scheduling jitter.
- Prevent unnecessary polling.
- Recover scheduling state after restarts.
- Apply backpressure when worker queues are overloaded.

Use Redis sorted sets or an equivalent justified mechanism for efficient due-job scheduling.

Persist necessary scheduling metadata in SQLite.

### Subscription lifecycle

When a user creates an alert:

1. Validate the item and market.
2. Find or create the shared market subscription.
3. Persist the alert.
4. Determine whether cached market data is usable.
5. Schedule collection if required.
6. Schedule initial evaluation when sufficient data exists.

When the last active alert for a market is deleted or paused, recurring collection should stop unless another module explicitly requires that market.

Do not scan the complete EVE market universe unnecessarily.

Prefer demand-driven collection.

Calculate and document how polling scales with unique item-region combinations, pagination and upstream request limits.

---

## 13. Redis infrastructure

Use Redis Streams with consumer groups for asynchronous job delivery.

Suggested streams:

- `jobs:market:orders`
- `jobs:market:history`
- `jobs:alerts:evaluate`
- `jobs:notifications`
- `jobs:auth:refresh`
- `jobs:static-data`
- `jobs:maintenance`
- `jobs:dead-letter`

Suggested cache and coordination keys:

- `market:orders:{region_id}:{type_id}`
- `market:history:{region_id}:{type_id}`
- `market:schedule`
- `lock:market:{region_id}:{type_id}`
- `lock:auth:{character_id}`
- `oauth:state:{nonce}`

Namespace keys to prevent collisions between environments.

Use explicit TTLs for temporary data.

### Reliability requirements

Implement:

- Consumer groups.
- At-least-once delivery.
- Job acknowledgements after successful durable processing.
- Pending-job recovery.
- Abandoned-job reclamation using supported Redis commands.
- Exponential backoff with jitter.
- Delayed retry scheduling.
- Dead-letter queues.
- Bounded concurrency.
- Stream retention.
- Ownership-aware leases.
- Graceful shutdown.

Do not implement retry backoff by creating unlimited sleeping Tokio tasks.

Do not rely solely on Redis Pub/Sub for critical jobs.

Use Redis AOF persistence in the production deployment.

Define the recovery process when Redis is restarted, unavailable or loses persisted data.

---

## 14. SQLite persistence

Use SQLx migrations.

SQLite is the authoritative database for user accounts, alert configuration, market data and durable business events.

Initial logical tables:

| Table | Responsibility |
|---|---|
| users | Discord identities and preferences |
| characters | Linked EVE characters |
| oauth_tokens | Encrypted OAuth credentials |
| eve_types | Item catalog |
| eve_regions | Region catalog |
| eve_systems | Solar system catalog |
| eve_stations | Station catalog |
| market_subscriptions | Shared market subscriptions |
| market_snapshots | Current market observations |
| market_history | Historical daily market records |
| market_alerts | User alert configuration and state |
| alert_events | Durable alert-trigger events |
| notifications | Delivery state and attempts |
| outbox | Durable pending integration events |
| job_executions | Operational job execution records |
| schema_metadata | Application-managed metadata if required |

The final physical schema may differ where justified.

### Database requirements

- Enable WAL mode.
- Enable foreign-key enforcement.
- Configure a busy timeout.
- Use short transactions.
- Coordinate concurrent writes.
- Avoid holding transactions open during network requests.
- Use parameterized SQL.
- Define appropriate indexes.
- Define uniqueness constraints.
- Define ownership relationships.
- Define retention behavior.
- Store timestamps consistently in UTC.
- Prevent invalid monetary values.
- Support database migrations.
- Support backup and restoration.

Use fixed-point integers or exact decimal representations for financial values.

Explicitly define the ISK storage scale, rounding rules and overflow limits.

Never rely on floating-point calculations for threshold decisions.

Account for Discord snowflake identifiers and EVE identifiers without introducing signed-integer overflow assumptions.

Do not store full market order books indefinitely unless justified by a documented requirement.

Persist sufficient market aggregates and location-specific observations to support alert evaluation and debugging.

### Retention defaults

Use configurable retention policies.

Provisional defaults:

- High-frequency market snapshots: 30 days.
- Daily historical market data: 365 days, subject to upstream availability.
- Detailed job execution records: 14 days.
- Notification and alert event records: 90 days.
- Active user configuration: until explicitly removed.

Ensure retention does not destroy records still required for correctness or idempotency.

Estimate database growth under representative workloads.

---

## 15. Transactional outbox

Implement the transactional outbox pattern.

When a database transaction creates a result that requires a subsequent asynchronous operation, write the corresponding outbox event in the same SQLite transaction.

Example:

1. Persist market snapshot.
2. Persist `MarketSnapshotUpdated` outbox event.
3. Commit transaction.
4. Outbox dispatcher publishes the evaluation job.
5. Record publication status.

Apply the same approach when creating alert notifications.

The outbox dispatcher must support:

- Safe retries.
- Idempotent publication.
- Recovery after crashes.
- Publication state tracking.
- Backpressure.
- Event schema versioning.
- Duplicate event handling.

Correctly handle the possibility that publication succeeds but marking the outbox record as published fails.

Design consumers to tolerate duplicate jobs.

Do not claim atomic transactions across Redis and SQLite.

---

## 16. EVE SSO authentication and security

Implement OAuth 2.0 authentication using official EVE SSO documentation.

### Authentication flow

1. User invokes `/eve-login`.
2. Application identifies the Discord user.
3. Application generates cryptographically random OAuth state.
4. Temporary state is stored in Redis with a short expiration.
5. User receives the EVE authorization URL.
6. EVE SSO authenticates the character.
7. EVE redirects to the Axum callback endpoint.
8. Application validates and atomically consumes the OAuth state.
9. Application exchanges the authorization code.
10. Application validates the returned identity.
11. Application persists the linked character.
12. Application provides a success or failure response.

Use PKCE if supported and appropriate for the selected OAuth client configuration.

### Security requirements

- Cryptographically secure randomness.
- Single-use OAuth state.
- Short authentication-state expiration.
- State binding to the requesting Discord user.
- JWT signature validation.
- Issuer validation.
- Audience validation.
- Expiration validation.
- Secure callback handling.
- HTTPS in production.
- Least-privilege scopes.
- Encrypted credential storage when retention is necessary.
- Authenticated encryption.
- Encryption keys stored outside SQLite.
- Key rotation planning.
- Secret redaction in logs.
- Authentication replay protection.
- Command-level authorization.
- Resource ownership validation.
- Rate limiting.
- Input validation.

Never request unrelated ESI scopes.

Public market endpoints should not require character access tokens.

Never expose Discord tokens, EVE OAuth secrets or encryption keys in logs, documentation, repository files, test fixtures or error responses.

Define user data deletion and account unlinking behavior.

Document security assumptions and threats in `docs/security/threat-model.md`.

---

## 17. Discord notification experience

Notifications should be useful, concise and visually consistent.

A market notification should include:

- Item name.
- Alert type.
- Region.
- Optional station.
- Buy or sell price classification.
- Current market price.
- Historical average where applicable.
- Percentage deviation where applicable.
- Configured threshold.
- Observation timestamp.
- Alert identifier.
- Market data freshness.

Example:

**Market alert triggered — Fullerite-C320**

Region: The Forge  
Price type: Sell  
Current price: 180,000 ISK  
7-day historical average: 150,000 ISK  
Current deviation: +20.00%  
Configured threshold: +15.00%

Where supported, include actions to:

- Pause the alert.
- Manage alerts.
- View relevant market information.

External market links must use verified URLs.

Generate market trend charts only if sufficient real market observations exist and the resulting implementation is justified.

Never display fabricated historical data.

### Delivery failures

Classify notification failures into:

- Temporary upstream failure.
- Rate limited.
- Permission denied.
- Cannot send messages to this user.
- Invalid destination.
- Authentication or application configuration failure.
- Unknown failure.

Apply bounded retries only where appropriate.

Permanent delivery failures should mark notification eligibility accordingly and become visible through account or alert-management commands.

Users should be able to re-enable notification attempts through explicit action.

---

## 18. Project repository structure

Use a Cargo workspace resembling:

    eve-companion/
    ├── Cargo.toml
    ├── Cargo.lock
    ├── AGENTS.md
    ├── README.md
    ├── CONTRIBUTING.md
    ├── SECURITY.md
    ├── CHANGELOG.md
    ├── Dockerfile
    ├── compose.yaml
    ├── .env.example
    ├── .gitignore
    ├── rust-toolchain.toml
    ├── apps/
    │   └── companion/
    ├── crates/
    │   ├── domain/
    │   ├── application/
    │   ├── discord/
    │   ├── esi/
    │   ├── auth/
    │   ├── storage/
    │   ├── jobs/
    │   ├── workers/
    │   └── observability/
    ├── migrations/
    ├── tests/
    ├── scripts/
    ├── docs/
    └── .github/
        └── workflows/

This is a proposed logical structure.

Review whether every proposed crate warrants its own compilation boundary.

Consolidate tightly related implementation components when appropriate to avoid excessive workspace fragmentation.

The domain and application layers must remain independent of infrastructure details.

Avoid circular crate dependencies.

Document the actual dependency graph.

---

## 19. Engineering documentation

Documentation is a first-class deliverable.

Before implementing substantial functionality, create a coherent documentation hierarchy.

Required documentation:

    docs/
    ├── README.md
    ├── product/
    │   ├── vision.md
    │   ├── requirements.md
    │   ├── mvp-scope.md
    │   ├── user-stories.md
    │   └── acceptance-criteria.md
    ├── architecture/
    │   ├── overview.md
    │   ├── domain-model.md
    │   ├── component-model.md
    │   ├── dependency-graph.md
    │   ├── event-model.md
    │   ├── worker-architecture.md
    │   ├── scheduling.md
    │   ├── database.md
    │   ├── redis.md
    │   ├── market-data.md
    │   ├── alert-engine.md
    │   └── notification-delivery.md
    ├── integrations/
    │   ├── discord.md
    │   ├── eve-esi.md
    │   └── eve-sso.md
    ├── research/
    │   ├── discord-platform.md
    │   ├── eve-esi.md
    │   ├── eve-sso.md
    │   ├── rust-dependencies.md
    │   └── technical-validation.md
    ├── security/
    │   ├── threat-model.md
    │   ├── authentication.md
    │   ├── secrets-management.md
    │   └── data-retention.md
    ├── operations/
    │   ├── deployment.md
    │   ├── configuration.md
    │   ├── observability.md
    │   ├── backup-restore.md
    │   ├── troubleshooting.md
    │   └── disaster-recovery.md
    ├── development/
    │   ├── getting-started.md
    │   ├── testing.md
    │   ├── coding-standards.md
    │   ├── adding-commands.md
    │   ├── adding-workers.md
    │   └── adding-modules.md
    ├── adr/
    └── superpowers/
        ├── specs/
        └── plans/

Adapt the Superpowers specification and plan paths to the installed skill requirements.

Avoid duplicated or contradictory documentation.

Define one authoritative location for each architectural concern.

Maintain the documentation alongside implementation changes.

### Architecture diagrams

Use Mermaid diagrams for:

- System context.
- Application components.
- Crate dependency graph.
- Worker lifecycle.
- Market data collection.
- Alert evaluation.
- OAuth flow.
- Notification delivery.
- Database relationships.
- Deployment architecture.
- Failure recovery.
- Alert state machine.

Diagrams must reflect actual implementation behavior.

### Architecture Decision Records

Create ADRs for significant decisions, including:

- Rust and Tokio.
- Modular monolith.
- Cargo workspace boundaries.
- SQLite as the authoritative database.
- Redis as cache and job infrastructure.
- Redis Streams.
- Transactional outbox.
- Market subscription deduplication.
- Historical average calculation.
- Alert threshold semantics.
- Worker concurrency.
- OAuth credential retention.
- Discord notification delivery.
- Database retention.
- Observability.
- Deployment topology.

Each ADR must include:

- Status.
- Context.
- Decision.
- Alternatives.
- Trade-offs.
- Consequences.
- Conditions that would justify reconsideration.

---

## 20. AGENTS.md

Create a root-level `AGENTS.md` containing persistent instructions for future coding agents.

Include:

- Project purpose.
- Architectural boundaries.
- Repository structure.
- Approved technology stack.
- Development commands.
- Testing requirements.
- Documentation requirements.
- Security constraints.
- Dependency management rules.
- Database migration rules.
- Worker implementation requirements.
- Error-handling conventions.
- Code-review expectations.
- Definition of done.

Explicitly require future agents to inspect relevant specifications and ADRs before changing architecture.

Require changes to be accompanied by updated documentation when behavior changes.

Do not allow agents to introduce new infrastructure without justification.

Do not allow agents to bypass tests or silently weaken acceptance criteria.

---

## 21. Configuration

Implement strongly typed configuration.

Provide `.env.example` containing documented placeholders.

Expected configuration categories include:

### Application

- Environment.
- HTTP bind address.
- Public base URL.
- Logging format.
- Log level.
- Shutdown timeout.

### Discord

- Application ID.
- Bot token.
- Public key if required.
- Installation URL or installation settings.
- Development guild ID if applicable.
- Notification delivery settings.

### EVE

- OAuth client ID.
- OAuth client secret where required.
- OAuth redirect URI.
- ESI base URL.
- User-Agent.
- Supported compatibility configuration.
- Request timeouts.

### Database

- SQLite database path or URL.
- Connection-pool limits.
- Busy timeout.
- Retention configuration.

### Redis

- Redis URL.
- Key namespace.
- Stream configuration.
- Retry settings.
- Lease timeouts.

### Workers

- Global concurrency.
- Worker-specific concurrency.
- Execution timeouts.
- Maximum attempts.
- Scheduler intervals.

### Market data

- Freshness limits.
- Snapshot retention.
- Default region.
- Supported historical windows.
- Alert cooldown defaults.
- User alert limits.

### Security

- Credential encryption key.
- OAuth state expiration.
- Rate-limiting configuration.

Configuration must fail fast when required values are missing or invalid.

Do not provide insecure production defaults.

Never commit real secrets.

---

## 22. Observability

Implement structured logging using `tracing`.

Every meaningful operation should carry appropriate correlation context.

Include:

- Job ID.
- Correlation ID.
- Worker type.
- Attempt count.
- Execution duration.
- ESI endpoint category.
- Result classification.

Avoid exposing private information and secrets.

Implement operational metrics such as:

| Metric | Purpose |
|---|---|
| jobs_queued_total | Scheduled job volume |
| jobs_completed_total | Successful jobs |
| jobs_failed_total | Failed jobs |
| job_duration_seconds | Execution latency |
| job_queue_depth | Queue backlog |
| workers_active | Active worker concurrency |
| esi_requests_total | API consumption |
| esi_rate_limited_total | ESI rate limiting |
| market_data_age_seconds | Market freshness |
| cache_hits_total | Cache effectiveness |
| alerts_triggered_total | Alert events |
| notifications_sent_total | Successful deliveries |
| notifications_failed_total | Failed deliveries |
| outbox_pending | Unpublished durable events |
| sqlite_write_duration_seconds | Database write performance |

Avoid high-cardinality metric labels such as individual Discord users, alert IDs or unrestricted item identifiers.

Expose:

- `/healthz`
- `/readyz`
- `/metrics`

Define the distinction between liveness and readiness.

Do not restart the entire application merely because an external API temporarily becomes unavailable.

Document recommended Prometheus queries and operational alert conditions.

A full monitoring stack is not required in the default deployment.

---

## 23. Error handling

Create explicit error categories.

Distinguish:

- Domain validation errors.
- Authentication errors.
- Authorization errors.
- Configuration errors.
- Transient infrastructure errors.
- Permanent infrastructure errors.
- Rate-limit errors.
- Upstream protocol errors.
- Missing market data.
- Stale market data.
- Internal application errors.

Use typed errors at domain and library boundaries.

Avoid panics for recoverable runtime conditions.

Do not use `unwrap()` or `expect()` in production paths unless the invariant is explicitly justified.

Errors presented to Discord users must be understandable without exposing internal implementation details.

Provide actionable messages where appropriate.

Use systematic debugging when investigating failures.

Fix root causes rather than suppressing symptoms.

---

## 24. Testing strategy

Follow the Superpowers test-driven development workflow.

For each behavior:

1. Write a failing test.
2. Confirm that it fails for the expected reason.
3. Implement the minimum correct functionality.
4. Confirm that the test passes.
5. Refactor while preserving behavior.
6. Run relevant regression tests.
7. Request review where appropriate.
8. Commit the verified implementation.

### Unit tests

Cover:

- Historical average calculations.
- Percentage deviations.
- Above and below threshold comparisons.
- Exact monetary arithmetic.
- Overflow protection.
- Zero-volume handling.
- Missing observations.
- Stale observations.
- Alert state transitions.
- Cooldowns.
- Hysteresis.
- One-time alerts.
- Repeating alerts.
- Ownership validation.
- Configuration validation.
- Retry classification.

### Property-based tests

Use property-based testing where valuable, especially for:

- Monetary calculations.
- Alert state transitions.
- Duplicate event processing.
- Scheduling invariants.
- Serialization compatibility.

### Integration tests

Cover:

- SQLite migrations.
- Repository behavior.
- Database constraints.
- Redis Streams.
- Consumer-group acknowledgements.
- Pending-job recovery.
- Lease ownership.
- Delayed retries.
- Transactional outbox.
- Duplicate event handling.
- Concurrent alert evaluations.
- OAuth state consumption.
- Worker execution lifecycle.
- Redis recovery.

### Mocked external API tests

Use mocked Discord and ESI APIs for:

- Successful responses.
- Pagination.
- Conditional responses.
- Cache expiration.
- HTTP timeouts.
- HTTP 429 responses.
- Server errors.
- Invalid response bodies.
- Partial pagination failures.
- Authentication failures.
- Invalid OAuth state.
- Token expiration.
- Notification delivery failures.

### End-to-end tests

Verify:

1. A user creates a market alert.
2. A shared subscription is created.
3. Market collection is scheduled.
4. A worker retrieves market data.
5. The observation is persisted.
6. An outbox event is published.
7. Relevant alerts are evaluated.
8. An alert event is created.
9. A notification job is delivered.
10. The notification outcome is recorded.

Also test the same sequence with:

- Duplicate jobs.
- Worker crashes.
- Redis interruption.
- Application restarts.
- Failed Discord delivery.
- Out-of-order market observations.

Live external API tests must be opt-in and must not run using production credentials in normal CI.

Inject time or use a testable clock abstraction so cooldown and scheduling tests remain deterministic.

Do not use unnecessary real-time sleeps in tests.

---

## 25. Performance and scalability

Design for incremental scalability without prematurely distributing the application.

Initial engineering targets:

- 1,000 registered users.
- 10,000 configured market alerts.
- 1,000 distinct tracked item-region combinations.
- Bounded market collection concurrency.
- Multiple users sharing market observations.
- Responsive Discord commands even during market collection.
- No unbounded task creation.
- Predictable SQLite database growth.

These are initial test targets, not verified production capacity promises.

Evaluate whether the unique-market target is sustainable under actual ESI request limits, pagination and caching behavior.

If upstream limits prevent the desired collection frequency:

- Adjust polling cadence.
- Apply quotas.
- Introduce backpressure.
- Prioritize active subscriptions.
- Expose data freshness.
- Document capacity constraints.

Do not violate upstream rate limits to achieve internal performance targets.

Measure:

- Command response latency.
- Alert evaluation throughput.
- Worker queue latency.
- SQLite write contention.
- Redis memory consumption.
- ESI request volume.
- Notification delivery throughput.
- Restart recovery behavior.

Document representative benchmark results.

---

## 26. Deployment

The MVP must be deployable using Docker Compose on a single Linux host.

Default deployment components:

1. EVE Companion Rust application.
2. Redis.
3. Persistent SQLite storage volume.

The application container may initially host:

- Discord integration.
- Axum HTTP server.
- Scheduler.
- Queue consumers.
- Worker runtime.
- Outbox dispatcher.

### Docker requirements

- Multi-stage Rust build.
- Appropriate runtime base image.
- Non-root execution.
- Minimal runtime dependencies.
- Health checks.
- Graceful termination.
- Persistent storage.
- External configuration.
- No embedded secrets.
- Explicit image versions.
- Documented resource requirements.

Redis must not be exposed publicly.

SQLite must be stored on appropriate local persistent storage.

Do not share the SQLite file across independent hosts using unsupported network filesystem configurations.

If multi-host writers become necessary, document PostgreSQL migration as a future architectural decision.

Production OAuth callbacks require HTTPS through an appropriate reverse proxy or ingress arrangement.

Document this separately from the two-container baseline.

### Backup and restore

Provide:

- Safe SQLite backup procedures.
- Redis persistence configuration.
- Restore instructions.
- Recovery verification.
- Backup retention recommendations.
- Procedures for rebuilding Redis state from SQLite.

Do not rely on copying a live SQLite database file without accounting for WAL consistency.

---

## 27. CI/CD

Implement GitHub Actions workflows.

At minimum, CI must run:

- Rust formatting validation.
- Clippy.
- Workspace compilation.
- Unit tests.
- Integration tests.
- Database migration validation.
- Dependency security auditing.
- Docker image build validation.

Use commands equivalent to:

    cargo fmt --all -- --check
    cargo clippy --workspace --all-targets --all-features -- -D warnings
    cargo test --workspace --all-features
    cargo build --workspace --release --locked

Adjust feature combinations where required and document them.

Include service containers or isolated test infrastructure for Redis integration tests.

Cache dependencies appropriately.

Never expose secrets to untrusted pull request workflows.

Support automated container builds for releases if appropriate.

Require successful verification before declaring a release ready.

---

## 28. Implementation phases

Create a granular Superpowers implementation plan.

Each task must identify:

- Purpose.
- Requirements addressed.
- Files created or modified.
- Dependencies.
- Tests.
- Implementation steps.
- Verification commands.
- Acceptance criteria.
- Review requirements.

### Phase 0 — Research and technical validation

- Inspect the environment.
- Research official APIs.
- Validate Discord installation contexts.
- Test proactive notifications.
- Validate EVE SSO behavior.
- Validate ESI endpoints and cache rules.
- Select compatible Rust dependencies.
- Document risks and findings.

### Phase 1 — Specifications and project foundation

- Create product documentation.
- Create architecture documentation.
- Create ADRs.
- Create `AGENTS.md`.
- Initialize Cargo workspace.
- Establish code-quality standards.
- Configure CI.
- Implement strongly typed configuration.
- Establish application startup and shutdown.

### Phase 2 — Persistence and worker infrastructure

- Implement SQLite migrations.
- Implement repositories.
- Configure Redis.
- Implement typed jobs.
- Implement Streams consumers.
- Implement scheduler infrastructure.
- Implement retry handling.
- Implement job leases.
- Implement transactional outbox.
- Implement worker supervision.

### Phase 3 — Discord and EVE authentication

- Implement Discord integration.
- Register global commands.
- Implement interaction authorization.
- Implement OAuth state management.
- Implement EVE SSO callback.
- Implement account persistence.
- Implement notification onboarding.
- Implement authentication commands.

### Phase 4 — Market intelligence

- Implement static data import.
- Implement autocomplete.
- Implement ESI HTTP client.
- Implement pagination.
- Implement rate-limit handling.
- Implement market orders collection.
- Implement historical data collection.
- Implement financial calculations.
- Implement shared subscriptions.
- Implement demand-driven scheduling.

### Phase 5 — Alert engine

- Implement domain alert entities.
- Implement absolute price alerts.
- Implement percentage deviation alerts.
- Implement alert state machine.
- Implement cooldown and hysteresis.
- Implement concurrency-safe evaluation.
- Implement alert management commands.
- Implement persistent alert events.

### Phase 6 — Notifications

- Implement notification formatting.
- Implement Discord delivery abstraction.
- Implement proactive DM delivery where supported.
- Implement guild-installation fallback onboarding.
- Implement delivery state.
- Implement delivery retries.
- Implement permanent failure handling.
- Implement notification action components.

### Phase 7 — Operational readiness

- Implement metrics.
- Implement structured logging.
- Implement health and readiness endpoints.
- Implement retention workers.
- Implement backup and recovery.
- Implement Docker Compose.
- Implement deployment documentation.
- Run end-to-end testing.
- Run failure-injection testing.
- Run representative performance tests.

### Phase 8 — Final review and release

- Review architecture against ADRs.
- Review security.
- Review code quality.
- Review database correctness.
- Review worker reliability.
- Review Discord compliance.
- Review ESI compliance.
- Review documentation.
- Execute final verification.
- Prepare the MVP release.

Do not consider a phase complete until its acceptance criteria are satisfied or an explicit blocker has been documented.

---

## 29. Subagent organization

When supported by Superpowers, use specialized subagents for independent tasks.

Suggested roles:

- Software architect.
- Rust application engineer.
- Discord integration engineer.
- EVE API integration engineer.
- Authentication and security engineer.
- Database engineer.
- Worker infrastructure engineer.
- Testing engineer.
- Documentation engineer.
- DevOps engineer.
- Code reviewer.

Assign tasks with clear ownership boundaries.

Parallelize only tasks that can safely proceed independently.

Do not allow multiple subagents to modify the same files or incompatible interfaces without coordination.

Establish shared interfaces before parallel implementation.

Use isolated worktrees where appropriate.

For every implementation task, require:

1. Specification compliance review.
2. Code quality review.
3. Relevant automated verification.

Reviewers must examine actual code and test evidence rather than accepting implementation summaries.

Fix review findings before marking the task complete.

---

## 30. MVP acceptance criteria

The MVP is complete only when the following conditions are satisfied.

### Discord and authentication

- Users can install the application in supported contexts.
- Global slash commands are registered correctly.
- Users can connect an EVE character.
- OAuth callbacks are securely validated.
- Users can disconnect their character.
- Users cannot access another user's configuration.
- Notification delivery capabilities are documented and tested.
- Unsupported notification scenarios have a supported fallback.

### Market functionality

- Users can find marketable items using autocomplete.
- Users can configure percentage deviation alerts.
- Users can configure absolute price alerts.
- Users can select supported regions and market scopes.
- Historical averages are calculated correctly.
- Market price semantics are documented.
- Missing or stale data does not produce false alerts.
- Users can list, pause, resume and delete alerts.

### Worker functionality

- Jobs are created and consumed correctly.
- Individual worker tasks terminate after completion.
- Worker concurrency is bounded.
- Duplicate jobs do not produce duplicate business events.
- Failed jobs are retried appropriately.
- Permanent failures are observable.
- Abandoned jobs can be recovered.
- Shared subscriptions prevent unnecessary duplicate collection.
- Inactive subscriptions stop unnecessary polling.

### Persistence

- SQLite migrations work on a fresh database.
- User configuration survives restarts.
- Alert evaluation state survives restarts.
- Market snapshots and historical data persist correctly.
- Transactional outbox events survive Redis interruptions.
- Redis scheduling state can be reconstructed.
- Backups and restoration are documented and tested.

### Security

- OAuth secrets are protected.
- Stored credentials are encrypted when retained.
- Secrets are not committed.
- Logs redact sensitive values.
- User resource ownership is enforced.
- Input is validated.
- External requests respect documented API policies.

### Engineering quality

- Formatting passes.
- Clippy passes.
- Unit tests pass.
- Integration tests pass.
- End-to-end tests pass.
- Docker image builds successfully.
- Docker Compose starts successfully with valid configuration.
- Architecture documentation matches the implementation.
- No known critical security or correctness issues remain.

Live external verification requiring unavailable credentials must be explicitly classified as incomplete rather than falsely reported as passed.

---

## 31. Definition of done

A task is done only when:

- Its requirements are implemented.
- Its behavior is covered by relevant tests.
- Its tests have actually been executed.
- Relevant regression tests pass.
- Formatting and static analysis pass.
- Security implications are considered.
- Error handling is implemented.
- Documentation is updated.
- Review findings are addressed.
- Verification evidence exists.
- Remaining limitations are documented.

A compiling implementation alone is not sufficient.

Do not use placeholder implementations, fake integrations or hardcoded responses in production paths.

Test doubles are permitted in test code.

Do not declare the application production-ready without concrete verification evidence.

---

## 32. Scope exclusions

The following are explicitly outside the MVP:

- Web dashboard.
- Mobile application.
- Automated trading.
- Automated in-game actions.
- Market manipulation.
- Manufacturing profitability calculations.
- Corporation management.
- Subscription billing.
- Premium tiers.
- AI functionality.
- Kubernetes deployment.
- Kafka integration.
- PostgreSQL migration.
- Multi-region deployment.
- Full high-availability infrastructure.
- Complete global market ingestion.
- Private structure market integration unless separately approved.

Design for reasonable extensibility, but do not build speculative features.

---

## 33. Project progress and reporting

Maintain a lightweight project status document.

Track:

- Completed phases.
- Current phase.
- Pending tasks.
- Technical blockers.
- Architectural decisions.
- Test results.
- Known defects.
- Remaining validation.
- External configuration requirements.

Keep the implementation plan updated.

Do not mark unexecuted tests as passing.

Do not silently remove requirements to make progress appear better.

Do not substitute mock verification for live external validation.

When encountering a blocker, document:

- What is blocked.
- Why it is blocked.
- What evidence supports the conclusion.
- What alternatives exist.
- Whether unrelated implementation can continue.
- What action is required from the project owner.

---

## 34. Final deliverables

At completion, provide:

1. A complete Rust Cargo workspace.
2. A functioning Discord integration.
3. Secure EVE SSO authentication.
4. Market price and historical data collection.
5. A reliable asynchronous worker runtime.
6. Redis Streams job infrastructure.
7. SQLite migrations and persistence.
8. Transactional outbox implementation.
9. Market average alerts.
10. Fixed market price alerts.
11. Alert management commands.
12. Private notification delivery where supported.
13. Operational metrics and structured logging.
14. Docker Compose deployment.
15. GitHub Actions workflows.
16. Comprehensive automated tests.
17. Complete technical documentation.
18. Architecture Decision Records.
19. Deployment and recovery instructions.
20. A final implementation and verification report.

The final report must distinguish implemented functionality, verified functionality, outstanding live validation, known limitations and recommended future improvements.

---

## 35. Official research starting points

Use current official documentation from:

- Discord Developer Documentation: https://discord.com/developers/docs
- Discord Developer Portal: https://discord.com/developers/applications
- EVE Developer Documentation: https://developers.eveonline.com/
- EVE ESI API: https://esi.evetech.net/
- Rust Documentation: https://doc.rust-lang.org/
- Tokio Documentation: https://tokio.rs/
- Redis Documentation: https://redis.io/docs/
- SQLite Documentation: https://sqlite.org/docs.html
- SQLx Documentation: https://docs.rs/sqlx/
- Superpowers: https://github.com/obra/superpowers

Verify the current location and applicability of specific documentation pages during research.

Record source URLs and verification dates in the relevant project documentation.

---

## 36. Initial execution instructions

Begin now.

Activate the appropriate Superpowers skills.

Inspect the repository and development environment before creating or modifying substantial files.

Treat this prompt as the initial product specification and architectural direction.

First produce:

1. A repository and environment assessment.
2. A technical research and validation plan.
3. A list of significant unresolved technical risks.
4. A proposed documentation structure.
5. A refined MVP design.
6. Initial architectural decisions.
7. A dependency-aware implementation roadmap.

Establish the project documentation and formal specification according to the Superpowers workflow.

Proceed through the required design and implementation approval checkpoints.

Once approved, execute the implementation plan using test-driven development and subagent-driven development where supported.

Continue systematically until the MVP acceptance criteria are satisfied or explicit external blockers prevent completion.

Prioritize correctness, security, reliability, maintainability and verifiable results over implementation speed.

Build EVE Companion as a foundation that future developers and coding agents can confidently extend.