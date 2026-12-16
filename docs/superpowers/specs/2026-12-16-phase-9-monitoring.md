# Phase 9 — Operational monitoring backend

Proposed on 2026-12-16. [Decision](../../adr/0026-work-verification.md) · [Implementation jobs](../plans/2026-12-16-phase-9-monitoring.md) · [Existing probes and metrics](../../operations/observability.md)

## Scope
Answer whether each subscribed market is fresh, every eligible alert has evaluated its current inputs and every due notification has a recorded outcome. A quiet market with zero crossings can be healthy. This is post-MVP work independent of Phase 8 live verification. Frontend discovery, navigation, visual design, framework, charts and page implementation remain open. No new service, external messages, synthetic trades, live test DMs or automatic remediation.

## Evidence contract
Use one injected UTC clock and a shared sampling cutoff. Classify each unit once per stage. Include expected count, completed or current count, outstanding count by reason, oldest overdue age, last successful observation when known and assessment time. Keep identifiers inside the owning adapters or typed internal joins. Expose aggregate counts and fixed reason codes only. Count each shared market once regardless of holder count.

| Stage | Required evidence and proposed initial rules |
|---|---|
| Collection | Partition demanded markets into fresh, stale and missing. Measure age from the latest complete observation under existing collector semantics. Warn after two configured refresh intervals without success from demand start or last success. Fail once age exceeds the configured freshness limit, including first-snapshot waits. Respect valid conditional refreshes and discard partial results. |
| Evaluation | Partition active alerts into current, waiting for valid inputs, pending evaluation and overdue. Match the latest usable snapshot for the correct scope and side. Average alerts also require proof of the baseline revision used, even when the snapshot timestamp is unchanged. Include creation and resume. Fail after two minutes of continuously outstanding eligible work. New snapshots must not reset an existing backlog. |
| Delivery | Reconcile eligible events against durable notification rows, including completed one-time alerts. Detect missing rows. Fail after five minutes past due, honoring future retry deadlines. Track stalled sending and blocking states using delivery recovery rules. Separate sent, cancelled, suppressed, failed and unconfirmed outcomes. Count each event once, independently of attempts. Sent means Discord accepted the request. |
| Platform | Report SQLite, Redis, gateway connection, last successful ESI observation, due outbox work and overdue jobs. Warn after ten minutes of continuously overdue work. Exclude future schedules and delayed retries. Distinguish Discord gateway connectivity from DM acceptance. |

Follow [alert semantics](../../architecture/alert-engine.md), [market rules](../../architecture/market-data.md) and [delivery recovery](../../architecture/notification-delivery.md). Missing price or baseline never counts as a successful evaluation. Distinguish normal lack of orders from missing collection, stale history and a lost demand hold. Report blocked inputs separately and surface broken prerequisites. Never treat a missing sample as zero.

## Assessment and incidents
- Use `healthy`, `idle`, `degraded`, `failing` and `unknown`. Warnings map to degraded, missed work beyond failure limits to failing. A required unavailable dependency fails its check. Unknown covers absent evidence, timed-out reads and samples older than two minutes. Preserve original timestamps on read.
- Overall priority is failing, unknown, degraded, healthy for active work, then idle when no work is expected. Check platform dependencies even when idle. A stale entire sample yields unknown. Keep last known incidents visible.
- Open one incident per component and reason. Update severity and affected count in place. Resolve only on positive recovery evidence or verified end of demand. Unknown never clears an incident. Surface new terminal delivery failures as warnings for the trailing 24 hours, with unconfirmed outcomes separate. A recipient rejection alone does not establish a Discord outage.
- Record transitions in structured logs. Keep current assessment readable without the frontend through bounded, low-cardinality metrics. Preserve `/healthz` and `/readyz` semantics. A stopped process cannot warn about itself.

## Cost and data lifetime
Sample once per UTC minute using one bounded recurring job with a timeout and idempotent slot key. Use indexed, batched reads and existing signals. No per-alert tasks, upstream probes, additional ESI requests or database work proportional to page views beyond bounded reads of stored results. Keep failures isolated from delivery. Target less than 10 MiB incremental steady-state resident memory at the existing capacity fixture. Measure before claiming it.

Store 15-minute UTC buckets for seven days (672 completed intervals plus the current interval per series). Keep the last gauge sample, sample coverage and distinct outcome counts per interval. Derive event totals from durable outcomes or transactionally deduplicated increments. Never sum gauges or infer totals from process counter differences across restarts. Mark incomplete intervals and gaps explicitly. Bound cleanup through existing retention, including resolved incidents after seven days. Preserve open incidents. Store no personal details, message content or raw errors. Include deletion and backup behavior in retention review.

## Proposed read API
All paths are GET under `/api/v1/monitoring`. Return JSON with `checked_at` (RFC 3339 UTC or null before first sample), `status`, `reasons` and route-specific data. Use integer counts, durations in seconds and null for unavailable measurements. No display formatting. Document exact schemas and fixtures alongside implementation.

| Path | Data |
|---|---|
| `/overview` | Stage summaries, platform checks, open incident count, last 24 hours of delivery outcomes and coverage |
| `/markets` | Demand partition, oldest age, refresh delays and upstream outcomes |
| `/alerts` | Evaluation partition, waiting reasons, evaluation lag, crossings and suppressions |
| `/notifications` | Outstanding, overdue and terminal outcomes, oldest due age and retry counts |
| `/history` | Ascending 15-minute buckets, explicit gaps, UTC half-open range from `from` to `to`, default last 24 hours, maximum seven days |
| `/incidents` | Open and recently resolved incidents with component, reason, severity, affected count, opened and resolved timestamps, cursor pagination up to 100 per request |

Require authenticated administrator authorization on every route. Return 401 for missing authentication, 403 for denied access, 400 for invalid ranges or cursors and 503 for unavailable storage. Use safe error codes and `Cache-Control: no-store`. A successful read can report unknown or failing. Keep routes off the public callback and unmounted in production without a real admin identity provider. Test the router with injected authorization in tests only. No implicit trust in loopback, headers or a Discord user login.
