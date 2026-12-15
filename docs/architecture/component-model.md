# Component model

Authoritative source for the workspace crates, the Module contract and their responsibilities.

Status: Phase 3 ports recorded; the rest is filled in as each crate lands.

## Ports in `kernel` (ADR 0018)
| Port | Purpose | Implemented by |
|---|---|---|
| `OneTimeStore` | Short-lived values read once (OAuth login state) | `platform-jobs` (Redis) |
| `NotificationSink` | One private message to a Discord user; one attempt, no retry | `platform-discord` |
| `ActiveAlertCount` | Active alerts per user, for account screens | the composition root (zero until Phase 5) |

Failures behind ports are `PortError { category, message }`; `DeliveryFailure` separates permanent from transient delivery errors.
