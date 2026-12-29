# Alert engine

Authoritative source for alert states, threshold semantics, cooldown, hysteresis, evaluation ordering and alert events.

Status: implemented in Phase 5 (`modules/market-alerts`). See [notification delivery](notification-delivery.md) for Phase 6.

## Alerts
An alert belongs to a Discord user (not to a character) and watches one shared market (`region_id + type_id`) in one scope (`region`, `npc-stations` or one `location`) on one side (`sell`: lowest sell order, `buy`: highest buy order; see [market data](market-data.md)).
- **Price alert** (`/eve-market-price-alert`): the price crosses an ISK amount. The amount is exact, above zero, at most two decimals.
- **Average alert** (`/eve-market-average-alert`): the deviation `(price - average) / average x 100` crosses a percentage of the regional volume-weighted average over a configured window (`MARKET__SUPPORTED_PERIODS_DAYS`, default 7, 14, 30, 90 days). The percentage is exact, above zero, at most two decimals, at most 10,000, and at most 100 below the average. The average is always regional; `npc-stations` and `location` alerts say so.
- Repeating (default) or one-time.
- Each user may hold `MARKET__MAX_ALERTS_PER_USER` alerts that are active or paused; the check and the insert are one statement, so concurrent creates cannot exceed it.

## Lifecycle and evaluation state
Lifecycle (`status`) and evaluation (`phase`) are separate, and both are separate from notification delivery (master prompt 10.1).
| Status | Meaning | Evaluated | Holds its market |
|---|---|---|---|
| `active` | normal | yes | yes |
| `paused` | `/eve-pause-alert` | no | no |
| `completed` | a one-time alert after its first event | no | no |
| `deleted` | `/eve-delete-alert`; hidden from the user, kept for its events until retention | no | no |

| Phase | Meaning |
|---|---|
| `unknown` | no valid evaluation yet (also after a resume) |
| `armed` | condition not met; the next crossing triggers |
| `met` | condition met and this crossing was handled |
| `waiting` | condition no longer met, but not past the hysteresis margin yet |

Pause works from `active`; resume from `paused`; delete from `active`, `paused` or `completed`. Repeating resume on an active alert repairs its market hold without re-arming or scheduling a second evaluation. Other invalid transitions answer "That alert is ..., so nothing changed." Resume resets the phase to `unknown`, so a condition that became true while paused triggers once (cooldown still applies), and queues an evaluation.

## Threshold semantics ([ADR 0010](../adr/0010-alert-threshold-semantics.md))
- Comparisons are inclusive: `>=` for above, `<=` for below. A below-average alert of 15 % fires when the deviation is `<= -15`.
- An alert triggers when its condition changes to met, not on every evaluation that finds it met. A new alert whose condition already holds triggers once at its first valid evaluation.
- While met, nothing more happens. The condition clears when the value moves strictly past the hysteresis boundary: `threshold - margin` for above, `threshold + margin` for below. Between the threshold and the boundary the phase is `waiting`; going back to met from there does not trigger.
- Hysteresis is off by default (margin 0). It is a percentage of the threshold for price alerts and percentage points for average alerts. It is stored per alert; no command sets it yet.

## Cooldown
Default `MARKET__ALERT_COOLDOWN_SECS` = 1,800 s, copied into the alert at creation. A crossing less than the cooldown after the last *triggered* crossing is **suppressed**: it is recorded as an event with outcome `cooldown`, the alert becomes `met`, and nothing is sent. The condition must clear again before the next crossing; when the cooldown expires while the condition still holds, nothing is sent. Suppressed crossings do not restart the cooldown. This bounds notifications to one per cooldown per alert and never queues them for later.

## Missing, stale and older data
- No matching order (`price` absent), no baseline, or a zero baseline: the alert is skipped and its state is untouched. A missing price is never zero.
- A stale observation (older than `MARKET__FRESHNESS_LIMIT_SECS`) neither triggers nor re-arms. The list shows the price as stale.
- Each alert stores `last_observed_at`, the snapshot time of the newest observation it evaluated. An observation older than that is rejected. An observation with the same time is evaluated again, so a new baseline changes an average alert without a new order snapshot.

## Evaluation
`Evaluator::evaluate_market` runs for three jobs on `jobs:alerts:evaluate`: `MarketSnapshotUpdated` and `MarketBaselineUpdated` (from market data, through the outbox) and `EvaluateMarketAlerts` (written by alert creation and resume in the same transaction). Each is only a trigger: the evaluator reads the latest snapshot and baseline through `MarketView`, so duplicate, late or reordered jobs cannot move an alert backwards. For every active alert on the market:
1. Read price and baseline once per scope, side and window.
2. Skip on missing, stale or older data.
3. Run the domain state machine with the injected clock.
4. Skip unchanged absolute alerts at the same observation time. Valid average evaluations always advance the version, even if the phase stays the same, so a worker with older history cannot overwrite the decision.
5. Otherwise, in one transaction: update the state with a compare-and-set on the alert's `version` (only if still `active`) and insert the event with key `alert:<id>:v<new version>`. If the version moved (a concurrent evaluation or a pause), reload the active alert, price and baseline before repeating (at most 5 times, then the job retries as transient).
6. After a one-time alert completes, release its market.

Workers may run in parallel (concurrency 4 per job type, timeout 60 s). The version check and the unique event key make each crossing produce at most one event under retries and concurrency. A failed event insert rolls back the state, so the retry records the crossing.

## Coverage proof (Phase 9)
Each alert records which inputs the evaluator last handled, so monitoring can tell a quiet market from a stalled evaluator:
- `covered_observed_at`, `covered_baseline_revision` (average alerts only) and `covered_inputs_valid`. A successful evaluation writes them in the same transaction as the state and event, so a rolled-back evaluation leaves no proof.
- A fresh snapshot with no order in the alert's scope and side writes `covered_inputs_valid = 0` with a plain update that does not touch `version`; the alert counts as waiting for valid inputs, not as stalled. Stale or missing snapshots write nothing.
- Creation and resume clear the proof, so a resumed alert needs a new evaluation before it counts as current.
- A new baseline revision (`market_data_baselines.computed_at`, exposed as `BaselineView::computed_at`) invalidates average coverage even when the order snapshot is unchanged.

## Alert events
`market_alerts_events` holds one row per crossing: outcome (`triggered` or `cooldown`), the price, baseline and deviation used, the observation time and a delivery decision made when the event is recorded:
| Delivery | When |
|---|---|
| `pending` | triggered, the user consented, no permanent delivery failure. The same transaction queues [delivery](notification-delivery.md). |
| `suppressed_cooldown` | the crossing fell inside the cooldown |
| `suppressed_no_consent` | the user never confirmed `/eve-test-notification` |
| `suppressed_blocked` | the user is in "needs attention" (`50278`, `50007`) |

Consent and "needs attention" come from the accounts module through `kernel::NotificationPolicy` (design section 10). A suppressed event is never sent later, so granting consent never produces a burst of old alerts. One-time alerts complete with their first `triggered` event, whatever its delivery.

## Market demand ([ADR 0021](../adr/0021-idempotent-market-demand-holders.md))
Each alert holds its market under the holder `market-alerts:<demand_key>` while `active`. Creation holds first (which also rejects unknown regions and non-marketable items) and inserts second; a failed insert releases the hold. Every status change commits, then syncs the hold until the committed status is stable. At every start `DemandSync::reconcile` makes the module's holders match active alerts with valid markets, which repairs a crash between the two commits. Other modules' holders are untouched.

## PostgreSQL concurrency ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md))
The per-user limit counts rows that may not exist yet, so creation first takes a transaction advisory lock keyed by the owner, then counts and inserts in a later statement. Pause, resume and delete lock the alert row (`FOR UPDATE`) first, then validate and update; an evaluation updates the same row before it writes a crossing, so the two run one after the other and an evaluation that loses sees the new status. Evaluation keeps its compare-and-set on `version` and the unique event key. Notification backfill inserts with `ON CONFLICT DO NOTHING` and enqueues only rows it inserted, so overlapping backfills neither fail nor send twice. Erasure locks the owner's alerts in id order before it deletes dependent rows. Counts and `MIN`/`MAX` aggregates read as `BIGINT`; nothing sums money in SQL.

## Commands
See [Discord integration](../integrations/discord.md).

## Go backend (G04)
Status: ported for the first complete workflow (`internal/modules/marketalerts`, composed in `internal/app/market.go`). The states, threshold semantics, cooldown, hysteresis and ordering above are unchanged.

- **Evaluation.** `application` evaluates one alert against one snapshot and baseline and returns a decision; `adapters/pgstore.WriteEvaluation` stores it in one transaction: the compare-and-set on `version`, the event (`ON CONFLICT DO NOTHING` on the crossing key `alert:<id>:v<new version>`), the notification row and the `SendNotification` outbox event with key `market-dm:<event>:<attempt>`. A stale version writes nothing.
- **Delivery.** A private decision per user. The worker claims the attempt before it sends (`pending` to `sending`), uses the nonce `eve:<event id>`, and sends at most 4 times. A row left in `sending` for more than 45 seconds is settled as `failed` with the reason `unconfirmed` and is never sent again; a lost answer is never resent blindly. `50007` and `50278` block the user and are never retried. Missing consent or a paused alert cancels the pending notification. The permission and block codes are mapped by `policy` in `internal/app/market.go` from the accounts module.
- **Limits and erase.** The per-owner limit uses the advisory-lock plus count-and-insert described above. Erasing a user marks their alerts deleted, deletes notifications, events and alerts, and releases their market holds; a market still held by someone else keeps collecting.
- **Not ported in G04.** The Discord commands (`/eve-market-price-alert`, `/eve-list-alerts` and the rest), their rendering and the notification pause button; alerts are created in tests through the store. The accounts module now reads the real alert count through the alerts store. A real process-kill test is not in place: the crash is simulated by setting the row to `sending` with an old timestamp and adding a duplicate job for the same attempt.
