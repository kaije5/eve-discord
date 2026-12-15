# Component model

Authoritative source for the workspace crates, the Module contract and their responsibilities.

Status: Phase 3 and Phase 5 ports recorded; the rest is filled in as each crate lands.

## Ports in `kernel` (ADR 0018)
| Port | Purpose | Implemented by |
|---|---|---|
| `OneTimeStore` | Short-lived values read once (OAuth login state) | `platform-jobs` (Redis) |
| `NotificationSink` | One private message to a Discord user; one attempt, no retry | `platform-discord` |
| `ActiveAlertCount` | Active alerts per user, for account screens | `market_alerts::AlertCounter` |
| `MarketDemand` | Idempotent per-holder market demand ([ADR 0021](../adr/0021-idempotent-market-demand-holders.md)) | `market_data::DemandPort` |
| `MarketView` | Price per market, scope and side with freshness; regional baseline | `market_data::MarketReader` |
| `CatalogLookup` | Local item, region and station search and lookup by id | `market_data::catalog::CatalogSearch` |
| `NotificationPolicy` | Whether a user may be sent notifications (consent, needs attention) | `accounts::AccountsService` |
| `CommandAdmission` | The shared per-user command limit | `accounts::AccountsService` |

Discord command data is `platform_discord::BotData`, a registry of module services by type ([ADR 0022](../adr/0022-shared-discord-data-and-cross-module-ports.md)).

Failures behind ports are `PortError { category, message }`; `DeliveryFailure` separates permanent from transient delivery errors.
