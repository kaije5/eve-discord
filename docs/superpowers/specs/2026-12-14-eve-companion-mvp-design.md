# EVE Companion MVP: design

Status: **approved by owner 2026-12-14**. Date 2026-12-14. Source specification: `docs/product/master-prompt.md` (the owner's master prompt, section numbers below as §n). Research: `docs/research/`. Where this document and the master prompt differ, this document records the decision and why.

## 1. Intent
A personal Discord application that links a player's EVE character and sends private notifications about EVE data. The MVP delivers market price alerts. The real goal is a platform: later use cases (manufacturing, wallet, industry jobs, and so on) are added as separate modules without changing the core.

Users: the owner and other EVE players who install the app on their own Discord account. No Discord server is required.

## 2. Goals, non-goals, anti-goals
**Goals**
- Alerts on absolute price and on percentage deviation from a volume-weighted historical average (§8, §9, §10).
- Proactive private DMs. The guild-install fallback is **deferred past the MVP** (owner decision 2026-12-14, reversing the earlier one). The `NotificationSink` port keeps it addable later.
- Shared market collection: cost scales with unique item-region markets, not with users (§4.5).
- One module per use case, enforced by the compiler.
- Correctness first: exact decimal money, no false alerts from stale or partial data.

**Non-goals** (§32): web dashboard, trading automation, billing, premium tiers, AI, Kubernetes, Kafka, PostgreSQL, whole-market ingestion, private-structure market integration, any module other than market alerts and accounts.

**Anti-goals** (a build that technically works but fails):
- A background task per user or per alert.
- Alerts fired from partial pagination, stale data, or a missing price read as zero.
- Secrets in logs, fixtures, repository or error messages.
- Claiming live behavior that only mocks verified.

## 3. Constraints
- Rust only for application logic. Tokio, Poise/Serenity, Axum, Reqwest, SQLx, Redis Streams (§4, §5). Versions in `docs/research/rust-dependencies.md`.
- SQLite is the source of truth; Redis state must be rebuildable from it (§4.4).
- ESI limits (live-verified): market-order group 12,000 tokens per 15 min at 2 per 200 response; history 100 req/min per IP; orders cached 5 min; history updates daily about 11:05 UTC; page size 1,000. Always send `User-Agent` and `X-Compatibility-Date`. Item-filtered requests only.
- Discord: interaction token 15 min; 50 requests per second; permanent send failures count toward a 10,000-per-10-minutes invalid-request cap. Never retry a permanent failure.
- EVE developer license: non-commercial, no monetization, no tracking players without their knowledge.
- Single Linux host with Docker Compose: app, Redis (AOF), SQLite volume (§26).
- Public HTTPS for the EVE SSO callback via **Tailscale Funnel** (owner decision). The host already runs Funnel on `hacktop.halfmoon-justitia.ts.net`; port 443 is in use by another service. Funnel only allows ports 443, 8443 and 10000, so the app needs its own funnel port (10000 appears free) or a path route. The callback URL is registered in the EVE app as `https://<host>.ts.net[:port]/<path>`. Funnel terminates TLS, so Compose needs no reverse proxy. Reliability depends on this host staying online; document it in `docs/operations/deployment.md`.

## 4. Approaches considered
| | Approach | Decision |
|---|---|---|
| A | One crate per use case on a small shared platform | **Chosen by owner** |
| B | One crate, feature-gated module folders | Rejected: boundaries are convention only |
| C | Runtime plugins or processes | Rejected: no stable Rust ABI, violates "no premature microservices" |

## 5. Architecture
Modular monolith, Cargo workspace. Modules depend on `kernel` and platform crates, **never on each other**. The layers of §4.2 (domain, application, adapters) apply inside each module.

```
apps/companion            composition root: config, startup, shutdown, enabled-module list
crates/kernel             ids, Isk/Decimal money, Clock, error categories, job envelope,
                          domain-event types, the Module trait, ports (NotificationSink, UserDirectory, ...)
crates/platform-storage   SQLx SQLite, pool, migration runner, repositories base, outbox store
crates/platform-jobs      Redis Streams queues, scheduler, leases, retries, DLQ, worker supervisor, outbox dispatcher
crates/platform-discord   Poise/Serenity transport, command registry, DM + guild delivery
crates/platform-eve       ESI client (limits, ETag, pagination), SSO client, SDE importer
crates/observability      tracing setup, metrics, /healthz /readyz /metrics
modules/accounts          /eve-login, /eve-logout, /eve-profile, /eve-test-notification, /eve-help, consent
modules/market-alerts     all §8-§11 market behavior
```
Platform crates are shared infrastructure, not use cases. The enabled-module list in `apps/companion` is the single place a new use case is added.

### 5.1 The Module contract
A module crate exposes one value implementing `kernel::Module`. It declares:
- slash commands (via `platform-discord` registration types),
- typed job handlers and their schemas (versioned),
- domain-event subscriptions,
- recurring schedules and the demand source it contributes to the scheduler,
- its migrations (embedded SQL, tables prefixed with the module name),
- a health probe and metric names.

`platform-jobs` and `platform-discord` collect these at startup. A module may publish and consume events only through `kernel` types and may call other modules only through `kernel` ports.

### 5.2 Data flow (market alerts)
1. Command validates input, finds or creates the shared `market_subscription` (`region_id + type_id`), persists the alert, schedules collection.
2. Scheduler enqueues `FetchMarketOrders` / `FetchMarketHistory` when due, using `Expires`, jitter and the token budget.
3. Worker fetches **all** pages or discards, computes the observation, and in **one SQLite transaction** writes the snapshot and a `MarketSnapshotUpdated` outbox row.
4. The outbox dispatcher publishes `EvaluateMarketAlerts` to Redis; consumers tolerate duplicates.
5. Evaluation (deterministic, idempotent, rejects older observations) writes alert state, an `alert_event` with a unique key, and a notification outbox row in one transaction.
6. `SendNotification` delivers via the `NotificationSink` port and records the result.

## 6. Decisions (design-level)
- **Market scope selector** (owner request). Per alert option `scope`: `region` (all orders in the region including player-structure orders), `npc-stations` (excludes structures, `location_id` above 1e12), or `location` (one named station or structure; the existing `station` argument). Default `region`. Every notification and list entry states the scope. Structure orders appear in regional ESI results (live-verified); using them does not integrate private structure markets.
- **Prices**: sell = lowest sell order, buy = highest buy order within scope. The exact executable-price rule (order `range` and `min_volume`) is defined in `docs/architecture/market-data.md` and must be written before the alert engine task.
- **Historical average**: volume-weighted over complete UTC days, regional only; `location` and `npc-stations` alerts disclose a regional baseline (§9.3). No fallback to CCP global averages.
- **Money**: `rust_decimal` in code; SQLite stores ISK as integer hundredths (`i64`), because ESI prices have at most 2 decimals. Overflow checked. No `f64` in threshold decisions.
- **Alert semantics**: threshold comparisons inclusive (§9.5). Trigger on transition to "condition met". Creating an alert whose condition is already met triggers once, if notification consent exists (§10.2). Default cooldown 30 min, hysteresis off. One-time alerts complete after their first durable event.
- **Notification transport**: user-install DM first. Error `50278` means app uninstalled, `50007` means blocked or DMs closed; both are permanent: stop retrying, mark the user "needs attention", show it in `/eve-profile` and `/eve-list-alerts`. There is no fallback in the MVP: the user sees why delivery stopped and re-enables attempts by an explicit action. Deferred fallback idea, not designed: a user-chosen private thread via a command such as `/eve-notify-here`; it needs the `bot` scope, which is untested.
- **OAuth credentials**: the MVP only needs identity, so no refresh token is retained unless a feature requires scopes (§11.6). If a zero-scope login is unsupported, request the smallest scope and discard the refresh token. Verified during Phase 3 (owner decision: no separate spike).
- **Migrations**: one shared migration history in SQLx; module tables prefixed (`market_alerts_*`, `accounts_*`).
- **Redis**: AOF in production. Streams per §13; retries by a delayed-job sorted set, not sleeping tasks.

## 7. Documentation and phases
Documentation tree, ADR list, `AGENTS.md`, configuration, observability, testing and deployment follow §13-§27 of the master prompt unchanged except where §6 above differs. Phases follow §28:

0 research (done except final live items) → 1 docs, workspace, CI, config → 2 storage and job infrastructure → 3 Discord and SSO → 4 market data → 5 alert engine → 6 notifications → 7 operations → 8 review and release.

Every phase ends with its acceptance criteria met or a documented blocker. The plan (next step) breaks each phase into TDD tasks with files, tests and verification commands.

## 8. Left to the builder
Exact crate-internal layout, trait signatures, table columns, Redis key shapes, stream names beyond §13, config crate choice, AEAD crate choice, time crate choice, `kernel` port signatures, Mermaid diagram content, and ADR wording. Record each non-trivial choice in an ADR.

## 9. Known unknowns (verify while building)
- PKCE with a client secret, zero-scope login, `localhost` redirect, refresh rotation, token lifetime, revoke format (`docs/research/eve-sso.md`).
- `If-None-Match` 304 behavior and its token cost; `range`/`min_volume` semantics; whether the market-order bucket is shared across hosts on one IP.
- "DMs from apps" privacy setting effect.
- `testcontainers` against podman on this host; otherwise CI service containers.
- SDE license, `published` field.

## 10. Calls made after the builder check (mine, correctable)
- **Identity and consent.** Alerts belong to the **Discord user**, not to a character. Market commands do **not** require `/eve-login`: public market data needs no EVE identity (§7.2 of the master prompt). Delivery requires notification consent (`/eve-test-notification`). An alert may be created without consent; it evaluates and records its `alert_event`, but the notification is recorded as `suppressed: no consent` and **not** sent later, so granting consent never produces a burst of old alerts. The command reply tells the user when consent is missing.
- **"Needs attention" state.** It is **per user**, separate from alert evaluation status (§10.1). While set, alerts keep evaluating and recording events; notifications are recorded as `suppressed: delivery blocked` and are not retried. The user clears it with `/eve-test-notification` or a button on `/eve-profile`, which sends a fresh test and sets the state from the result.
