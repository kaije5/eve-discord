# ADR 0009: Historical average calculation

## Status
Accepted and implemented in Phase 4 (`HistoryCollector` baselines).

## Context
Percentage alerts need a baseline that is reproducible and honest about its scope (master prompt 9.3; ESI history is regional, daily).

## Decision
Volume-weighted average over complete UTC days in the selected window: `sum(daily_average x daily_volume) / sum(daily_volume)`, in exact decimals. Missing days are skipped, zero total volume or no history yields no baseline (never zero, never a CCP global average). Station or location alerts disclose a regional baseline.

## Alternatives
Simple mean of daily averages (distorted by thin days); CCP global average price (different quantity, rejected by the spec).

## Trade-offs
Thin or missing history produces no alert rather than a questionable one.

## Consequences
Baseline is recomputed when history updates (about 11:05 UTC daily).

## Reconsider when
Station-level history becomes available.
