# Requirements

Authoritative source for numbered product requirements. Each requirement points to the master prompt section that defines it in full (`docs/product/master-prompt.md`) and to the document that will hold the detailed behavior.

| ID | Requirement | Source | Detail lives in |
|---|---|---|---|
| R1 | Users link an EVE character through EVE SSO and can unlink it | 7.2, 16 | `docs/security/authentication.md` |
| R2 | Users create absolute-price and percent-deviation alerts with direction, region, price type, scope and repeat options | 8.1, 8.2 | `docs/architecture/alert-engine.md` |
| R3 | Users list, pause, resume and delete only their own alerts | 8.3 to 8.6 | `docs/architecture/alert-engine.md` |
| R4 | Item, region and station autocomplete uses local static data, never live ESI | 8.8 | `docs/integrations/eve-esi.md` |
| R5 | Prices are exact decimals; thresholds are inclusive; missing, stale or partial data never triggers | 9, 10 | `docs/architecture/market-data.md` |
| R6 | Market data is collected once per region and item and shared across users | 4.5, 9.1 | `docs/architecture/scheduling.md` |
| R7 | Alerts trigger on condition transitions with cooldown; duplicates never produce duplicate events | 10 | `docs/architecture/alert-engine.md` |
| R8 | Notifications are delivered privately; permanent failures stop retries and are visible to the user | 11.4, 17 | `docs/architecture/notification-delivery.md` |
| R9 | Secrets are never exposed; credentials are encrypted when retained | 16 | `docs/security/secrets-management.md` |
| R10 | The system respects ESI and Discord rate limits and exposes data freshness | 6, 25 | `docs/architecture/scheduling.md` |
| R11 | Configuration fails fast; logs are structured and redacted; health and metrics endpoints exist | 21, 22 | `docs/operations/` |
| R12 | Deployable with Docker Compose on one Linux host; backups and restore documented | 26 | `docs/operations/deployment.md` |
| R13 | New use cases are added as modules without changing the core | 4.2, design 5 | `docs/development/adding-modules.md` |
