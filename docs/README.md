# EVE Companion documentation

Each concern has exactly one authoritative document. When behavior changes, update the document in the same change. `scripts/check-docs.sh` verifies that the tree below exists.

Source specification: [master prompt](product/master-prompt.md). Approved design: [MVP design](superpowers/specs/2026-12-14-eve-companion-mvp-design.md). Current status: [project status](project-status.md).

## Product

<<<<<<< HEAD
**Current delivery cycle** — [L02 to L03 Go migration plan](superpowers/plans/2026-12-28-go-migration.md) · [Reusable interfaces and acceptance cases](superpowers/specs/2026-12-28-go-interfaces.md) · [Production loop](superpowers/specs/2026-12-23-production-loop-design.md) · [L02 Today](adr/0039-today-attention-port.md) · [Go migration decision](adr/0040-go-backend-migration.md) · [Go contracts and wire forms](adr/0041-go-contracts-and-wire-forms.md) · [Go job engine](adr/0042-go-job-engine.md) · [Cutover ledger and retirement](adr/0044-cutover-ledger-and-retirement.md) · [Retire the Rust backend](adr/0045-retire-the-rust-backend.md) · [Build baseline](development/build-baseline.md) · [Capacity results](development/capacity-results.md) · [G06 exit report](development/g06-exit-report.md) · [G08 retirement gate](development/g08-retirement.md) · [Migration contracts](../contracts/README.md)
=======
**Current delivery cycle** — [L02 to L03 Go migration plan](superpowers/plans/2026-12-28-go-migration.md) · [Reusable interfaces and acceptance cases](superpowers/specs/2026-12-28-go-interfaces.md) · [Production loop](superpowers/specs/2026-12-23-production-loop-design.md) · [L02 Today](adr/0039-today-attention-port.md) · [Go migration decision](adr/0040-go-backend-migration.md) · [Go contracts and wire forms](adr/0041-go-contracts-and-wire-forms.md) · [Go job engine](adr/0042-go-job-engine.md) · [Cutover ledger and retirement](adr/0044-cutover-ledger-and-retirement.md) · [Build baseline](development/build-baseline.md) · [Capacity results](development/capacity-results.md) · [G06 exit report](development/g06-exit-report.md) · [G08 retirement gate](development/g08-retirement.md) · [Migration contracts](../contracts/README.md)
>>>>>>> origin/main

[Personal-first roadmap](product/expansion-roadmap.md) · [P01–P10 delivery plan](superpowers/plans/2026-12-17-personal-first.md) · [P06 colonies plan](superpowers/plans/2026-12-22-p06-colonies.md) · [Colonies and forecasts](adr/0035-colonies-and-forecasts.md) · [Personal module specs](superpowers/specs/2026-12-17-personal-modules.md) · [P02 grants design](superpowers/specs/2026-12-18-p02-grants-design.md) · [P02 plan](superpowers/plans/2026-12-18-p02-grants.md) · [Credential retention](adr/0029-credential-retention-and-grants-module.md) · [P03 stock plan](superpowers/plans/2026-12-18-p03-stock.md) · [Inventory and reservations](adr/0030-inventory-and-reservations.md) · [P04 obligations plan](superpowers/plans/2026-12-18-p04-obligations.md) · [Contracts and obligations](adr/0031-contracts-and-obligations.md) · [P05 transport plan](superpowers/plans/2026-12-18-p05-transport.md) · [Trips and custody](adr/0032-trips-and-custody.md) · [P07 industry plan](superpowers/plans/2026-12-22-p07-industry.md) · [Industry plans](adr/0034-industry-plans.md) · [Industry](integrations/industry.md) · [P09 finance plan](superpowers/plans/2026-12-22-p09-finance.md) · [Financial review](adr/0036-finance.md) · [P08 planner plan](superpowers/plans/2026-12-22-p08-planner.md) · [Production planner](adr/0037-production-planner.md) · [L01 design](superpowers/specs/2026-12-23-l01-fill-in-from-eve-design.md) · [L01 plan](superpowers/plans/2026-12-23-l01-fill-in-from-eve.md) · [Fill in from EVE](adr/0038-fill-in-from-eve.md) · [Corporation scenarios](product/corporation-roadmap.md) · [Shared services decision](adr/0027-companion-web-and-discord.md) · [Web-first workspaces](adr/0028-web-first-workspaces-and-eve-sign-in.md) · [Web API](integrations/web-api.md) · [Corporation backlog](superpowers/plans/2026-12-16-wormhole-operations.md) · [Wanderer integration](integrations/wanderer.md) · [Platform design](superpowers/specs/2026-12-16-platform-expansion-design.md) · [P01 web plan](superpowers/plans/2026-12-16-w01-web-foundation.md)

[vision](product/vision.md), [requirements](product/requirements.md), [MVP scope](product/mvp-scope.md), [user stories](product/user-stories.md), [acceptance criteria](product/acceptance-criteria.md)

## Architecture
[overview](architecture/overview.md), [domain model](architecture/domain-model.md), [component model](architecture/component-model.md), [dependency graph](architecture/dependency-graph.md), [event model](architecture/event-model.md), [worker architecture](architecture/worker-architecture.md), [scheduling](architecture/scheduling.md), [database](architecture/database.md), [PostgreSQL schema and transfer](architecture/postgres-schema.md), [Redis](architecture/redis.md), [market data](architecture/market-data.md), [alert engine](architecture/alert-engine.md), [notification delivery](architecture/notification-delivery.md)

## Integrations
[Discord](integrations/discord.md), [EVE ESI](integrations/eve-esi.md), [EVE SSO](integrations/eve-sso.md)

## Research (Phase 0)
[Discord platform](research/discord-platform.md), [EVE ESI](research/eve-esi.md), [EVE SSO](research/eve-sso.md), [Rust dependencies](research/rust-dependencies.md), [technical validation](research/technical-validation.md)

## Security
[threat model](security/threat-model.md), [authentication](security/authentication.md), [secrets management](security/secrets-management.md), [data retention](security/data-retention.md)

## Operations
[Phase 9 monitoring proposal](superpowers/specs/2026-12-16-phase-9-monitoring.md) · [Implementation jobs](superpowers/plans/2026-12-16-phase-9-monitoring.md)

[deployment](operations/deployment.md), [configuration](operations/configuration.md), [observability](operations/observability.md), [monitoring API](operations/monitoring-api.md), [monitoring runbook](operations/monitoring-runbook.md), [backup and restore](operations/backup-restore.md), [troubleshooting](operations/troubleshooting.md), [disaster recovery](operations/disaster-recovery.md), [release](operations/release.md)

## Development
[getting started](development/getting-started.md), [testing](development/testing.md), [coding standards](development/coding-standards.md), [adding commands](development/adding-commands.md), [adding workers](development/adding-workers.md), [adding modules](development/adding-modules.md), [MVP release review](development/release-review.md), [frontend](development/frontend.md) · Web visual system: [DESIGN.md](../DESIGN.md), product context: [PRODUCT.md](../PRODUCT.md)

## Decisions and plans

[PostgreSQL migration assignments](superpowers/plans/2026-12-18-postgresql.md) · [Storage decision](adr/0033-postgresql-and-checked-sql.md)
[ADRs](adr/), [specs](superpowers/specs/), [plans](superpowers/plans/)
