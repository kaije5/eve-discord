# Notification delivery

Market alerts use private Discord DMs through `NotificationSink`. [ADR 0013](../adr/0013-discord-notification-delivery.md) defers guild delivery. [ADR 0023](../adr/0023-durable-market-notification-attempts.md) explains how attempts survive restarts.

## Market message

The alert number, item, scope, region, order side and inclusive threshold identify the rule. The price and any regional average and signed deviation come from the same durable event. A subsequent market refresh must never replace them. Location buy alerts explain that orders placed elsewhere are excluded.

The observation appears as both an absolute Discord timestamp and a relative timestamp. The latter shows the age when the user reads the DM, even after a queue delay. Catalog labels are shortened individually to preserve the threshold and timestamps within the embed limits.

## Delivery and retries

1. Evaluation writes the alert state, crossing, eligible delivery row and first outbox job in one transaction. Cooldown, no consent and blocked delivery produce only a suppressed event. Granting consent never queues suppressed events.
2. On upgrade, startup imports Phase 5 pending crossings in batches of 100. Paused and deleted alerts are cancelled. Active and completed one-time alerts remain eligible. The DM always shows the original observation age.
3. The supervisor leases each `SendNotification` job. Two can run at once. The job timeout is 45 seconds. The worker verifies that event and alert owners match, renders the original observation, rechecks permission and conditionally claims the exact pending attempt. Pausing or deleting cancels pending work. A request already in flight can finish.
4. The Discord adapter opens a DM channel and sends the embed with nonce enforcement. The application allows 20 seconds for the call. No database transaction spans the request. The adapter uses Serenity's rate limiter.
5. The worker commits the result and any next attempt together. At most four send attempts are allowed. Temporary failures, timeouts and rate limits use delays of 2, 4 and 8 seconds, extended to respect a longer retry hint from the sink. SQLite holds the deadline. Redis loss and redelivery cannot reset the counter. Supervisor retries of infrastructure failures use the original job key.
6. A successful response records `sent`. Exhaustion, unknown client errors and authentication failures record `failed`. Permission denial, invalid destinations, Discord 50278 (uninstalled) and 50007 (blocked or closed DMs) stop sends and mark the account as needing attention. The intermediate `blocking` state lets a replay finish the account update without resending. Only a fresh successful test clears the block. The profile and alert list expose eligibility.

## Monitoring
Sampling reads delivery state only and never sends. How rows and outcomes map to monitoring reasons is in [observability](../operations/observability.md#delivery-and-platform-job-93). A row is stuck when it stays `sending` or `blocking` for 45 seconds or more, the same rule startup recovery uses.

## Failure windows

A process crash after a claim can leave the result unknown, including when the process stopped before the request. Startup and redelivery mark claims at least 45 seconds old as failed with reason `unconfirmed`. Younger claims remain visible as in progress or unconfirmed. The worker never resends an abandoned claim. If Discord accepts a message but the HTTP call times out, a scheduled retry uses the same nonce. Discord only checks recent nonces, so a delayed retry can still duplicate a DM. A crash before storing a permanent rejection can also lose the account-level reason.

When Discord has answered but saving the result fails, the worker retries the save up to three times without sending again. If every try fails the job errors and the row stays `sending` until it is marked `unconfirmed`. A stored result and any account block carry the time the request started, the same marker explicit test messages use. An older delayed rejection therefore cannot overwrite a newer successful test.

The worker counts sends, terminal failures and scheduled retries in process and traces the correlation id, attempt, outcome and safe failure category. Prometheus export belongs to Phase 7. See [Discord integration](../integrations/discord.md) for user controls.
