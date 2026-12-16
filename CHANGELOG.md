# Changelog

## Unreleased — 0.1.0 release candidate
- Version tags publish the smoke-tested Linux amd64 image to GitHub Container Registry for digest-pinned Compose deployments.
Not tagged. The live checks in [the release checklist](docs/operations/release.md) must pass first.

- Phase 0 research and approved MVP design.
- Phase 1: workspace, documentation skeleton, repository policies, typed configuration, start-up and shutdown.
- Phase 2: SQLite persistence, transactional outbox, Redis Streams workers, leases, retries and dead letters.
- Phase 3: Discord commands and EVE SSO login (`/eve-login`, `/eve-logout`, `/eve-profile`, `/eve-test-notification`, `/eve-help`).
- Phase 4: shared market data collection from ESI, SDE catalog, order snapshots and daily history.
- Phase 5: price and historical-average alerts with cooldown, and the alert commands.
- Phase 6: private Discord notifications with durable delivery and notification buttons.
- Phase 7: `/readyz`, `/metrics`, structured job logs, retention, Docker Compose, backup and restore, failure scenarios and a simulated load measurement.
- Phase 8:
  - `/eve-delete-account` removes a user's character links, settings, alerts, crossings and notification records (ADR 0025).
  - Production requires a contact in the ESI user agent.
  - `.env` is read only from the working directory and rejected as a whole when malformed.
  - A second SIGTERM or Ctrl-C exits at once.
  - Fatal start-up errors reach the structured log.
  - The image health check follows the bind address, and the image gives the app user only `/app/data`.
  - Release reviews are recorded in `docs/development/release-review.md`.
