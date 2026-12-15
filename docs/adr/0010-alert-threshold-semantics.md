# ADR 0010: Alert threshold semantics

## Status
Accepted, implemented in Phase 5 (`modules/market-alerts`)

## Context
Alerts must fire on meaningful transitions, not on every evaluation (master prompt 9.5, 10).

## Decision
Comparisons are inclusive (`>=` above, `<=` below). An alert triggers when its condition changes to met. Creating an alert whose condition is already met triggers once if consent exists. Default cooldown is 30 minutes; hysteresis is off by default. One-time alerts complete after their first durable event. Missing, stale or partial data never triggers.

## Alternatives
Fire on every met evaluation (spam); exclusive comparisons (surprising at exact thresholds).

## Trade-offs
A condition that stays met produces no repeat until it clears and re-arms.

## Consequences
Evaluation is deterministic and idempotent, rejects older observations, and uses unique keys for alert events. "If consent exists" is refined by design section 10: without consent the crossing is still recorded as an event, its notification is recorded as suppressed and never sent later ([alert engine](../architecture/alert-engine.md)).

## Reconsider when
Users ask for reminders while a condition persists.
