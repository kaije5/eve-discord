# Wanderer → EVE Companion · W04 integration plan

**Feasibility: documented; private map untested.** Checked 2026-12-16. Read-only from Companion. No need to migrate maps. The first use case is a private highsec-exit watch, not a second map editor.

## What we verified

- Wanderer documents a per-map Bearer key from map settings and a JSON:API v1 surface.[1]
- The hosted OpenAPI document returned HTTP 200. It lists GET `/api/v1/map_systems`, `/api/v1/map_connections` and `/api/v1/map_system_signatures`. Connection attributes include `solar_system_source`, `solar_system_target`, `mass_status`, `time_status`, `ship_size_type` and `wormhole_type`.[3]
- The events guide documents `connection_added`, `connection_updated`, `connection_removed` and signature changes, with SSE replay or signed webhooks. Community Edition can require feature flags.[2]
- **Do not assume the combined path.** The guide shows `/api/v1/maps/{map_id}/systems_and_connections`; hosted OpenAPI lists `/maps/{map_id}/systems_and_connections` instead.[1][3] Start with separate collections. Validate actual response shapes and pagination on the chosen instance before relying on them.
- The public schema lists write operations too.[3] Treat the key as potentially privileged. Read-only is a client restriction unless scoped permissions are confirmed. The public schema is not proof of private access, allowed redistribution, field values, service limits or an enabled stream.

## Admin preflight · before writing a production adapter

**Pilot access pending.** The corporation uses `https://wanderer.ltd`. The project owner is not a map administrator and will need to request access. Do not connect to the private map until an administrator approves the integration and its audience. W01–W03 can proceed independently.

1. Confirm the map identifier, home system, who can see that map and who may authorize its use. Confirm API availability, limits and a revocation contact. An alliance map is not permission to share intel with every corp member.
2. With explicit approval, configure a dedicated least-privilege credential in server secret storage. Bind one allowed HTTPS origin and map to one organization. Use an Authorization header only. No browser, query string, forwarded redirects, Discord, traces, snapshots of raw payloads or committed keys. Allow only the required GET routes.
3. On an authorized test map, compare system IDs, links, status codes, timestamps, deleted edges and permission scope against the UI. Document redacted schema observations, not live routes. If system identifiers cannot be resolved, stop before route ranking. Unknown enums stay unknown.
4. Verify event availability independently. If events are unavailable, use rate-limited scheduled snapshots with visible latency. If reads are unavailable, leave watches disabled and allow manually reported scouting tasks. No scraping. If the authorized audience cannot be kept current, do not distribute intelligence.

## Implementation sequence · after W02 and W03

**A. Snapshot.** Add a proposed `modules/intel` service behind a kernel port. Approve an ADR for a dedicated HTTP adapter and dependency checks before extending the current Reqwest boundary. Use short-lived jobs, shared per map, not per subscriber. Fetch all pages, enforce map identity, resolve both ends, reject incomplete or inconsistent generations and recheck when changes race pagination. Persist the normalized graph and its version atomically in SQLite. No notifications on the initial baseline. Retain minimal IDs, status, timestamps and provenance only; agree expiry and purge rules before collection.

**B. Exits.** Walk connected wormhole edges from the configured home with cycle detection. Identify highsec endpoints from versioned system data. Use a separately validated known-space gate graph for distance from each exit to the selected destination. Evaluate gate security along the whole gate leg, not just the exit. Show wormhole count, gate count, policy, last sync, last actual observation if known, weakest reported link and a permission-checked Wanderer link. No route, unknown distance and stale information are different states. Evaluate the pure graph logic in `eve-master` before reuse; no runtime dependency. Never infer exact remaining mass or remaining lifetime.

**C. Watch.** A verified member chooses destination, maximum gate jumps, gate security policy and notification preference on either surface. Match only changes into eligibility. Store a stable route fingerprint based on ordered connection identities and gate path, not sync time. Deduplicate per org, watch and qualifying episode. Suppress stale, EOL, critical or unknown conditions from positive recommendations; offer a manual scout check instead. Recheck current audience and graph generation before private delivery, opening a link, claiming or dispatching. Redact even task titles for viewers without map rights.

**D. Faster updates.** Prefer outbound server-side SSE when available: the guide shows `/api/maps/{mapId}/events/stream` with event filters and reconnect backfill.[2] Approve the lifecycle of a supervised stream separately from short-lived workers. Treat events as hints for coalesced refresh, not as transactions. Deduplicate replay, checkpoint durably, resync on gaps and periodically reconcile even when connected. A signed webhook is an alternative, not a second requirement. No public receiver in the pilot.

**E. Withdrawal.** On an affected edge change, suspend the recommendation, supersede the private view and mark linked work for recheck. A delayed or failed refresh cannot certify a route. On 401/403 disable access and notify the responsible admin privately; on 429 respect retry timing; on timeouts mark age and back off. Never remove stock, cancel a purchase or erase an assigned job. Resume recommendations only after successful full reconciliation and fresh evidence.

## Acceptance and rollback

- First tests: partial page, wrong map, loop, disconnected exit, highsec exit with a lowsec gate leg, unknown status, EOL, stale sync, repeated updates, revoked member, Redis restart, two simultaneous claimants and removal while a notification is queued. Use a fake clock and sanitized fixtures, never production data in CI.
- Pilot: baseline silently → observe one real qualifying update → compare gate count and status with a scout → deliver privately once → claim across surfaces → observe withdrawal → verify a revoked member sees nothing. Distinguish simulated failure cases from actual live checks. Record latency, stale duration, duplicate notifications, redacted errors and last successful sync, never route labels in metrics.
- Disable watches and ingestion per organization; revoke the secret, invalidate derived intel and purge according to policy. Retain generic task history without confidential details. Personal alerts and unrelated operations remain available.

## Sources

[1] https://wanderer.ltd/news/api-modernization — Wanderer — API v1
[2] https://wanderer.ltd/news/webhooks — Wanderer — Real-time events
[3] https://wanderer.ltd/api/v1/open_api — Wanderer — hosted OpenAPI schema
