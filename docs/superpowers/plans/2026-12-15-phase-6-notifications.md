# Phase 6 — Notifications

Follow master prompt sections 11 and 17, the approved design sections 6 and 10 and ADR 0013. Guild delivery is deferred. Write and run failing tests before each implementation step.

1. Format private market DMs from the recorded crossing. Cover both thresholds, scope, location buy limitations, signed deviation, observation time, freshness and Discord embed limits.
2. Enqueue a typed SendNotification job in the evaluation transaction only for pending events. Add durable attempts and outcomes through a new migration. Test duplicate evaluation, rollback, restart and the handling of pre-migration pending events without replaying suppressed alerts.
3. Register delivery in the composition root. Recheck permission and ownership before sending through NotificationSink. Persist the outcome without holding a transaction over Discord I/O. Test duplicate jobs, concurrent claims, timeouts, retry exhaustion and the crash window after sending. Use a stable event identifier for Discord deduplication where supported.
4. Classify Discord failures and schedule bounded retries only for temporary failures and rate limits. Stop on 50278 and 50007, update account eligibility through a kernel port and test explicit recovery, profile and list visibility and suppression while blocked.
5. Add authorized pause, management and market detail actions. Test forged, stale and cross-user interactions and completed one-time alerts.
6. Exercise the full path with real Redis and SQLite and mocked external services. Run workspace checks, document operational limits and record opt-in live Discord evidence separately.

## Progress on 2026-12-15

All six implementation tasks are in place. The [delivery policy](../../architecture/notification-delivery.md) describes the retry and crash behavior. [Project status](../../project-status.md) records verification and the outstanding opt-in live checks.
