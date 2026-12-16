# MVP scope

Authoritative source for what is in and out of the MVP. Detail and rationale: `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md`; original wording: `docs/product/master-prompt.md` sections 7, 8 and 32.

## In scope
- Install on a personal Discord account; slash commands work without owning a server.
- EVE SSO login and logout: `/eve-login`, `/eve-logout`, `/eve-profile`, `/eve-test-notification` (consent and DM test), `/eve-delete-account` (delete all personal data), `/eve-help`.
- Market alerts: `/eve-market-price-alert` (absolute ISK threshold) and `/eve-market-average-alert` (percent deviation from a volume-weighted historical average over 7, 14, 30 or 90 days), each with a per-alert market scope (`region`, `npc-stations` or one location).
- Alert management: `/eve-list-alerts`, `/eve-delete-alert`, `/eve-pause-alert`, `/eve-resume-alert`.
- Private DM notifications, with clear handling when a user blocks or uninstalls the app.
- Shared market data collection, SQLite persistence, Redis job processing, transactional outbox, metrics, health endpoints, Docker Compose deployment, CI.

## Out of scope (explicit)
Web dashboard, mobile app, trading automation or in-game actions, market manipulation, manufacturing or other profitability calculations, corporation management, billing and premium tiers, AI features, Kubernetes, Kafka, PostgreSQL, multi-region or high-availability deployment, whole-market ingestion, private-structure market integration.

## Deferred past the MVP (owner decisions)
Guild-install notification fallback (DM-first only; the delivery interface keeps it addable).
