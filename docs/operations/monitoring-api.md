# Monitoring read API

Authoritative source for the private `/api/v1/monitoring` routes (Phase 9 job 9.5). Decision: [ADR 0026](../adr/0026-work-verification.md). What the numbers mean: [observability](observability.md#sampling-history-and-incidents-phase-9-job-94). Specification: [Phase 9](../superpowers/specs/2026-12-16-phase-9-monitoring.md).

Status: implemented and tested with an **injected** authorizer. **Not mounted in production**: no administrator identity provider exists, so the routes answer `404` like any unknown path, and production start-up refuses an authorizer (`start_with_admin`). Real authorization, and a frontend page that consumes this contract, are separate work.

## Boundary
- Six `GET` routes, all under `/api/v1/monitoring`. Any other method answers `405`, any other path under the prefix `404`.
- Every route first asks an `AdminAuthorizer` (`monitoring_api::AdminAuthorizer`). Nothing is read before it answers `Allowed`. It must not trust loopback, the peer address, a client-chosen header or a Discord login. No implementation ships; tests inject one.
- The routes read stored aggregates only (`MonitoringReads`). They never collect evidence, enqueue or schedule work, call ESI, Redis or Discord, or send a message, and a test asserts the outbox, schedules, executions and history are unchanged after every route (and after a `POST`).
- Every response, including errors, carries `Cache-Control: no-store`.
- The EVE callback path may not be `/api/v1/monitoring` or under it, with or without the API mounted; start-up fails with a collision error. With web enabled the existing rule (callback not under `/api/`) already covers it.

## Common fields
Every success body has `schema_version` (`1`; a breaking change raises it), `checked_at` (RFC 3339 UTC, whole seconds, of the stored sample, or `null` before the first), `status`, `reasons`, `stale` and `sample_age_seconds`.
- No sample yet: `status` `unknown`, `reasons` `["evidence_missing"]`, `checked_at` `null`.
- Sample older than 120 s by the live clock: `status` `unknown`, `reasons` `["evidence_stale"]`, `stale` `true`, stage statuses shown as `unknown`; `checked_at` and every other timestamp stay the original ones. At exactly 120 s the sample is still current.
- A successful read can report `unknown`, `degraded` or `failing`: the HTTP status is about the request, not the system.
Counts are integers, durations are seconds, unavailable measurements are `null`, there is no display formatting. Timestamps are `YYYY-MM-DDTHH:MM:SSZ`.

## Routes
| Path | Extra fields |
|---|---|
| `/overview` | `stages` (collection, evaluation, delivery), `platform`, `open_incidents` (`degraded`, `failing`), `delivery_outcomes_24h`, `coverage_24h` |
| `/markets` | `stage` (collection), `last_esi_success_at` |
| `/alerts` | `stage` (evaluation), `evaluation_lag_seconds`, `suppressed_24h`, `crossings_24h` (crossings created in the last 24 hours, counted from the event's creation time whatever became of them: still pending, sent or suppressed; a delivery that finishes now for an older crossing does not enter it; `null` when there is no delivery assessment) |
| `/notifications` | `stage` (delivery), `outcomes_24h`, `retries_scheduled` |
| `/history?from=&to=` | `from`, `to`, `bucket_seconds` (900), `buckets` |
| `/incidents?limit=&cursor=` | `incidents`, `next_cursor` |

A stage object: `stage`, `status`, `reasons`, `expected`, `current`, `outstanding` (reason code to count), `oldest_due_age_seconds`, `last_success_at`, `observed_at`, `outcomes_24h`. A platform object: `status`, `reasons`, `dependencies` (`dependency`, `available` or `null`, `required`), `oldest_due_age_seconds`, `last_esi_success_at`, `observed_at`. `coverage_24h`: `expected_buckets` (the number of 15-minute buckets the 24-hour range overlaps, normally 96 or 97; `buckets_with_samples` plus `gap_buckets` always equals it), `buckets_with_samples`, `complete_buckets`, `gap_buckets`, `samples`, `unknown_samples`.

Example `/overview` (abridged):
```json
{
  "schema_version": 1,
  "checked_at": "2027-01-16T00:10:00Z",
  "status": "failing",
  "reasons": ["alert_pending"],
  "stale": false,
  "sample_age_seconds": 12,
  "stages": [
    { "stage": "evaluation", "status": "failing", "reasons": ["alert_pending"],
      "expected": 3, "current": 1, "outstanding": { "alert_pending": 2 },
      "oldest_due_age_seconds": 200, "last_success_at": "2027-01-16T00:09:30Z",
      "observed_at": "2027-01-16T00:10:00Z", "outcomes_24h": {} }
  ],
  "platform": { "status": "healthy", "reasons": [], "dependencies": [
      { "dependency": "sqlite", "available": true, "required": true } ],
    "oldest_due_age_seconds": null, "last_esi_success_at": "2027-01-16T00:09:40Z",
    "observed_at": "2027-01-16T00:10:00Z" },
  "open_incidents": { "degraded": 0, "failing": 1 },
  "delivery_outcomes_24h": { "sent": 3, "suppressed": 1 },
  "coverage_24h": { "expected_buckets": 97, "buckets_with_samples": 1, "complete_buckets": 0,
    "gap_buckets": 96, "samples": 2, "unknown_samples": 0 }
}
```

### History
`from` and `to` are RFC 3339 UTC (`Z` or `+00:00`; any other offset or fraction is invalid). The range is half open: buckets whose start is at least `from` (rounded down to a bucket) and before `to`. Default `to` is now and `from` is 24 hours earlier. The range must be positive and at most seven days. Buckets are ascending. Each has `start`, `gap` (no sample landed in it), `complete` (samples exist, no pause above 150 s, first sample close to the start), `samples`, `unknown_samples`, `max_gap_seconds`, `first_sampled_at`, `last_sampled_at` and `series` (`overall`, `collection`, `evaluation`, `delivery`, `platform`, each with `last_status`, `worst_status`, `expected`, `current`, `outstanding`, `oldest_due_age_seconds`, `outcomes_24h`). A gap bucket has `gap` `true`, zero samples and an empty `series`: downtime never reads as healthy. `outcomes_24h` is a trailing-window gauge as last observed, never a per-bucket total.

### Incidents
Newest first, open and recently resolved (seven days). `limit` 1 to 100 (default 50). `cursor` is the `next_cursor` of the previous page; treat it as opaque (today a positive decimal id). `next_cursor` is `null` on a short page. Each incident: `id`, `component`, `reason`, `severity` (`degraded` or `failing`), `affected`, `opened_at`, `updated_at`, `resolved_at` or `null`.

## Errors
Body `{"error":{"code":"…"}}`; codes are fixed and carry no internals.

| Status | Code | When |
|---|---|---|
| 400 | `invalid_range` | `from` or `to` unparsable, not UTC, not positive, or longer than seven days |
| 400 | `invalid_cursor` | `cursor` empty, not a positive decimal integer, or out of range |
| 400 | `invalid_limit` | `limit` empty, not a decimal integer, 0, or above 100 |
| 400 | `invalid_query` | unknown or repeated parameter |
| 401 | `unauthenticated` | the authorizer found no valid identity |
| 403 | `forbidden` | a valid identity without administrator rights |
| 404 | `not_found` | unknown path under the prefix (and every path when the API is not mounted) |
| 405 | `method_not_allowed` | not `GET` |
| 503 | `storage_unavailable` | a stored-result read failed; the cause is logged by category only |

Validation runs after authorization and before any read.

## Redaction
Bodies hold statuses, fixed reason and outcome codes, counts, ages and timestamps. They carry no user, workspace, character, alert or message data and no error text; a test walks every key of every route and rejects personal names.

## Remaining prerequisites
A real administrator identity provider and its review; mounting in production only after that; a frontend. Until then follow the [monitoring runbook](monitoring-runbook.md), which lists the remaining prerequisites, and use the metrics in [observability](observability.md#sampling-history-and-incidents-phase-9-job-94) and the structured logs.
