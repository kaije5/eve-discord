# Changelog

Stable release pending the [live checklist](docs/operations/release.md).

- The Go backend replaced Rust in production on 2026-12-31 (G07). The Rust build is retired by a dedicated change that merges only after the [G08 gate](docs/development/g08-retirement.md) holds ([ADR 0045](docs/adr/0045-retire-the-rust-backend.md)); the entries below describe behavior both backends share.

- PostgreSQL replaces SQLite as the source of truth ([ADR 0033](docs/adr/0033-postgresql-and-checked-sql.md)). Compose runs a private PostgreSQL 17 service (`POSTGRES_PASSWORD` in `.env`; the old `EVE_COMPANION__DATABASE__PATH` is refused), `scripts/backup.sh` and `scripts/restore.sh` use `pg_dump` and restore into a new database with verification, and CI runs every database and Redis test and checks all SQL against the migrated schema. The SQLite tools remain for the migration only. Production was cut over on 2026-12-20 with `v0.1.0-rc.2` ([project status](docs/project-status.md#postgresql-cutover-2026-12-20)).
- Inventory asset resolution now classifies `AutoFit` (ships/deployables in space) and additional ESI bay/delivery flags instead of marking them `unresolved`, logs exact `missing_parent_flags` and `unknown_flags` counts per sync, omits disappeared zero-eligible ghost rows from the stock overview, and cleans up `Not counted` / `Unresolved` badges and solar-system labels in the web stock table.
- Stock under a corporation structure that ESI reports as a missing item is no longer unresolved: an item in a `Hangar` under a missing parent id roots at that id (a place that takes a private alias); every other missing-parent case stays unresolved. The next asset sync recomputes the stock and logs how many assets this rule resolved ([ADR 0030 amendment](docs/adr/0030-inventory-and-reservations.md#amendment-structures-reported-as-items)) Deployed to production with `v0.1.0-rc.3` on 2026-12-20.
- Loose modules, charges, blueprints, drones, subsystems and fighters in a hangar now count as available stock instead of "Not counted". Only ships, containers and types of unknown category stay assembled. The catalog import stores the SDE category of each type (migration 0002 re-imports the catalog on the next start) and the next asset sync of each character recomputes its stock ([ADR 0030 amendment](docs/adr/0030-inventory-and-reservations.md#amendment-assembled-modules-and-blueprints)).
- Finance (P09, [ADR 0036](docs/adr/0036-finance.md)): manual purchases, sales and transfers plus an optional wallet import, with a web Finance view (`/app/finance`) that separates realized results from unresolved sales, supports manual entries, fee entry, activity classification and deletion of manual records; a realized result appears only when fees and cost basis are reconciled. Off by default (`FINANCE__ENABLED`, imports `FINANCE__IMPORTS_ENABLED`); migration `0020`.
- Production planner (P08, [ADR 0037](docs/adr/0037-production-planner.md)): goals split each input into stock, local forecast and purchase, with one pickup and one shopping suggestion per input revision, explicit replan after a missed pickup, trip and pickup reconciliation, consumption once and export of delivered surplus only. Off by default (`PLANNING__ENABLED`, suggestions `PLANNING__SUGGESTIONS_ENABLED`); migration `0030`. No web route or Discord command yet.
- Fill in from EVE (L01, [ADR 0038](docs/adr/0038-fill-in-from-eve.md)): manufacturing recipes from the SDE, a character's blueprints, jobs, skills and standings from ESI, install cost from public cost indices and adjusted prices plus the pilot's facility profile, prefill, adoption and read-only job reconciliation. Unknown stays unknown, and material and install-cost figures say "formula not yet checked in game" until the owner's comparison passes ([procedure](docs/integrations/industry.md#comparing-an-esi-filled-plan-with-the-install-dialog), still open). Off by default behind five `INDUSTRY__*` switches; migrations `0040` to `0045`. No web route or command yet.
- Today page (L02, [ADR 0039](docs/adr/0039-today-attention-port.md)): one list of what needs you now, what blocks a goal and what is worth a look, built from extractor expiry, contract deadlines, trip custody, finished jobs, planning exceptions and EVE sync problems, with snoozes that end when the facts change. New Industry, Colonies and Planning pages, and Settings grouped by category with an information bubble on every option.
- Version tags publish the smoke-tested Linux amd64 image to GitHub Container Registry for digest-pinned Compose deployments.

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
