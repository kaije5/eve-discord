# ADR 0008: Market subscription deduplication

## Status
Accepted and implemented in Phases 4 and 5 (`market_data_subscriptions`, holders per ADR 0021).

## Context
ESI market limits are shared; a thousand users watching one item must not cost a thousand requests (master prompt 4.5, 9.1; `docs/research/eve-esi.md`).

## Decision
A shared subscription is keyed by `region_id + type_id`. Alerts reference a subscription; the scheduler polls per subscription and stops when no active alert references it. Orders are always requested with `type_id`; whole-region fetches are forbidden (428 pages for The Forge).

## Alternatives
Poll per alert (simple, quadratic cost); poll whole regions (856 tokens per cycle for one region).

## Trade-offs
One subscription serves many scopes, so scope filtering (region, NPC stations, one location) happens locally on the collected orders.

## Consequences
Capacity is bounded by unique item-region pairs and pages per item against 12,000 tokens per 15 minutes.

## Reconsider when
ESI changes limits or filtering, or an item routinely exceeds one page.
