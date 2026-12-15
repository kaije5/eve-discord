# Notification delivery

The market alert formatter produces a private embed for the existing Discord DM adapter. The delivery worker and actions are still planned in [Phase 6](../superpowers/plans/2026-12-15-phase-6-notifications.md).

## Market message

The alert number, item, scope, region, order side and inclusive threshold identify the rule. The price and any regional average and signed deviation come from the same durable event. A subsequent market refresh must never replace them. Location buy alerts explain that orders placed elsewhere are excluded.

The observation appears as both an absolute Discord timestamp and a relative timestamp. The latter shows the age when the user reads the DM, even after a queue delay. Catalog labels are shortened individually to preserve the threshold and timestamps within the embed limits.

## Delivery policy

[ADR 0013](../adr/0013-discord-notification-delivery.md) specifies private DMs, bounded retries for rate limits and transient failures, and explicit recovery after a block or uninstall. The alert engine already records suppression for cooldown, missing consent and blocked delivery. These events are never queued later. Pending events currently remain in SQLite.
