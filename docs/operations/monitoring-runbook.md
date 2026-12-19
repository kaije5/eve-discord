# Monitoring runbook

Authoritative source for responding to work-verification signals and for what is still missing before the monitoring can be consumed by a person without a shell.

Status: Phase 9 backend complete (jobs 9.1 to 9.6). The administrator identity provider, a frontend and alert routing are not built; see [Remaining prerequisites](#remaining-prerequisites). Rules and definitions are in [observability](observability.md); the read API is in [monitoring-api](monitoring-api.md).

## What this answers
`/readyz` says PostgreSQL and Redis answer. The monitoring says whether the work the application promised is getting done: markets collected, alerts evaluated against the newest data, crossings delivered. A process can be ready and still have stopped evaluating; the drills below show exactly that case.

## Where to look
There is no dashboard yet. Use the metrics and the structured logs:

```
curl -s http://127.0.0.1:8766/metrics | grep -E '^monitoring_'
docker compose logs --since 30m companion | grep -E 'monitoring (incident|evidence unavailable)'
```

| Signal | Meaning |
|---|---|
| `monitoring_sample_age_seconds` | Age of the newest sample by the live clock. It grows when the sampler stops, so an alert on it still works when the sampler is dead. Above 120 the whole report reads `unknown` |
| `monitoring_status{component,status}` | One-hot status per `overall`, `collection`, `evaluation`, `delivery`, `platform` |
| `monitoring_oldest_due_age_seconds{component}` | Age of the oldest overdue unit (absent when nothing is overdue or the sample is stale) |
| `monitoring_open_incidents{severity}` | Open incidents by `degraded` or `failing`; absent from the scrape when the count could not be read (never a stand-in zero) |
| log `monitoring incident` | One line per opened, changed or resolved incident: `transition`, `component`, `reason`, `severity`, `affected` |
| log `monitoring evidence unavailable` | A provider failed or timed out: `stage` and error category only |

## Responding to an incident
Find the component and reason in the `monitoring incident` log, then follow the row. Every check below uses commands from [troubleshooting](troubleshooting.md).

| Component | Reason | Meaning | First checks |
|---|---|---|---|
| `collection` | `market_missing`, `market_stale` | A market with a holder has no snapshot or its last complete observation is old | `esi_requests_total` by outcome and `esi_rate_limited_total`; ESI status; collection job failures in `job_executions` |
| `evaluation` | `alert_pending` | An alert has not been evaluated against the newest snapshot for longer than 120 s | Is the evaluation consumer running (`job attempt finished` for `MarketSnapshotUpdated`)? Is the `jobs:alerts:evaluate` queue draining (`job_queue_depth`)? Readiness can be green |
| `evaluation` | `alert_baseline_outdated` | An average-based alert is waiting for its baseline recomputation | History collection (`market_data_age_seconds`), the history job |
| `evaluation` | `alert_demand_missing` | An active alert has no demand hold, so its market is not collected for it | Resuming the alert writes its demand hold again (`/eve-resume-alert`); look for the failed demand write that lost it |
| `delivery` | `delivery_overdue` | A notification is due and not claimed | Consumer of `jobs:notifications`; `job_queue_depth` for the notifications queue; the delivery worker's retry and rate-limit logs |
| `delivery` | `delivery_stuck_sending` | A send was claimed more than 45 s ago and never recorded | Discord latency or an outage. The same 45 s rule is the startup recovery rule: a claim that is never recorded is marked unconfirmed, not sent again |
| `delivery` | `delivery_blocked_account` | An account repair after a permanent rejection did not finish | The delivery worker's logs for the account update; a replay finishes the block without resending |
| `delivery` | `delivery_row_missing` | A triggered event has no notification row | Treat as a defect: the row is written with the event. Keep the logs and open an issue |
| `delivery` | `delivery_failed`, `delivery_unconfirmed` | A delivery ended in a terminal failure or an unknown outcome in the last 24 h | Degraded warning, cleared only when the failure leaves the window. Recipient rejections (`50278`, `50007`) are not counted as failures |
| `platform` | `dependency_unavailable` | The database (reported as `sqlite`) or Redis (required) or the gateway (optional) is down | `/readyz`, container state, free disk |
| `platform` | `platform_work_overdue` | The oldest due outbox row or schedule is overdue | Dispatcher and scheduler logs; Redis health |
| any | `evidence_missing`, `evidence_stale`, `evidence_inconsistent` | The monitoring itself cannot read this stage | Never an incident by itself. Read `monitoring evidence unavailable`; check the sampler job |

Silence is not recovery. An `unknown` stage, a failed read or a stale sample neither opens nor clears an incident. An incident resolves only when the stage is readable and the reason is gone.

## Drills
The drills are tests in `apps/companion/tests/operations_e2e.rs` (names beginning `drill_`) that run the real evidence providers and the real sampler over the real scheduler, dispatcher and supervisor with an injected clock. They need `REDIS_URL` (see [testing](../development/testing.md)). Each states what the report must say while one thing is broken:

| Drill | Breakage | What it verifies |
|---|---|---|
| Quiet healthy market | none | Twelve samples a minute apart are `healthy` with no reasons, no incident, a complete history bucket and no upstream request made by sampling |
| Halted evaluation | The evaluation consumer is not registered; collection keeps running | `/readyz` conditions (database and Redis ping) stay green and platform is `healthy`, while evaluation is `failing` with `alert_pending`. The age never decreases when a newer snapshot arrives. One incident per reason across eleven samples; the same incidents survive a restart with a new sampler; restoring the consumer drains the backlog and resolves every incident without opening a new one; history records the failing stretch |
| Delayed delivery | A send never returns (Discord accepts and does not answer) | Delivery is `failing` with `delivery_stuck_sending` and only delivery; one incident; when the send returns the message is recorded once and the incident resolves |
| Stopped sampler | No samples for four minutes while workers run | Sample age passes 240 s and every status reads `unknown`; the open incident is neither resolved nor duplicated; after resuming, the bucket records a gap above 150 s and is not `complete` |
| Restart and recovery | Redis namespace lost and the sampler rebuilt mid-incident | Covered inside the halted-evaluation drill: incident ids, opened times and open set unchanged |

Observed limitation, pinned by the stopped-sampler drill: after a sampling pause longer than 150 s the earlier age of a backlog cannot be proven, so a stall that is still there restarts its age from the newest snapshot. Its incident may resolve on the first sample after the pause and reopen once the age passes the limit again. There is never more than one open incident for one component and reason. A pause is visible in the history bucket where sampling resumes (`max_gap_ms`), not in the bucket that ends at the pause.

## Remaining prerequisites
Nothing in Phase 9 depends on these, and none of them is built:

1. **Administrator identity.** `AdminAuthorizer` has no implementation, so the monitoring API is not mounted anywhere and production refuses an injected one. A reviewed administrator identity provider (and its ADR) must exist first.
2. **A consumer.** No page reads the documented contract. Frontend work is separate.
3. **Alert routing.** The application exposes metrics only. No Prometheus, Alertmanager or notifier is part of the deployment, so nobody is paged. Rules for the metrics above are in [observability](observability.md#alert-examples-promql) once a scraper exists.
4. **Independent checks.** The monitoring runs inside the process it watches. An external uptime check and a live delivery canary (a real message to a test account) are not provided and are a separate decision; the drills used mocked ESI and a recording sink.
5. **Redis stream backlog.** Published but unconsumed jobs are not read; they show up as lag in the evaluation and delivery stages.
6. **Single gateway shard.** The gateway check assumes one shard.
7. **Real-world calibration.** Limits (120 s, 300 s, 600 s) are the ADR 0026 defaults, set without production traffic. Watch for flapping on a real deployment before alerting on them.
