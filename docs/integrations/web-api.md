# Web API (browser sign-in and `/api/v1`)

Authoritative source for the browser-facing routes of EVE Companion. Decision: [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md). Login and session rules: [authentication](../security/authentication.md#browser-sign-in-and-sessions-p01-adr-0028). Configuration: `EVE_COMPANION__WEB__*` in [configuration](../operations/configuration.md).

Status: routes implemented in P01 slice 3, web shell (`apps/web`, served under `/app/`) in slice 4. Run in a real browser only against mocked API answers; not run against a real EVE SSO (see [project status](../project-status.md)).

## Availability
The routes exist only when `EVE_COMPANION__WEB__ENABLED=true`. When it is off, `/api/...` answers `404` like any unknown path and the EVE callback behaves exactly as before for Discord. Enabling web requires `EVE__REDIRECT_URI` on the same origin as `APP__PUBLIC_BASE_URL` (the login cookie must return with EVE's redirect) and a callback path outside `/api/`. Both are checked at start-up. Redis must be reachable: sessions live there, and a failing session store denies requests instead of allowing them.

## Routes
| Method and path | Purpose | Success | Failure |
|---|---|---|---|
| `GET /api/v1/session/login?return=/app/…` | Starts a browser sign-in. Sets the login cookie and redirects to EVE. `return` is optional; only a local path equal to or under `/app` is kept, anything else becomes `/app/`. | `303` to EVE | `429` page when more than 60 sign-ins start in a minute (one global bucket); `5xx` page |
| `GET {EVE__REDIRECT_URI path}` | The one EVE callback, shared with Discord login. A state started by the browser needs its login cookie and ends in a session; any other state is a Discord login as before. | Browser: `303` to the return target with the session cookie. Discord: the existing "linked" page | `400` page; a browser failure page never mentions Discord commands |
| `GET /api/v1/me` | The signed-in workspace: characters, whether Discord is connected, and the anti-forgery token. | `200` JSON | `401 unauthenticated` (a dead session also clears its cookie), `503 unavailable` (session store down; the cookie is kept) |
| `GET /api/v1/dashboard` | The Discord side of the signed-in workspace: notification consent, delivery health and the active alert count. | `200` JSON | `401 unauthenticated`, `503 unavailable`, as for `/me` |
| `POST /api/v1/session/logout` | Ends this browser session. Does not unlink EVE characters or touch Discord. Idempotent. | `204`, cookie cleared | `403 forbidden` (wrong or missing `Origin`, missing or wrong `X-CSRF-Token`), `401`, `503` |
| `GET /api/v1/grants` | The signed-in workspace's permission grants and the features that can be offered (P02, [ADR 0029](../adr/0029-credential-retention-and-grants-module.md)). | `200` JSON | `401`, `503`; `404 not_found` when grants are off |
| `POST /api/v1/grants` | Starts a permission consent for one of the workspace's characters. Body `{"character_id": "…", "features": ["…"]}`. Returns the EVE authorization URL; the browser then goes to EVE and comes back through the one shared callback. | `200` `{"authorize_url": "…"}` | `400 bad_request` (malformed body), `400 rejected` (with a fixed `message`, for example an unknown feature or an unconfirmed character), `404 not_found` (a character that is not in this workspace), `403 forbidden` (origin or `X-CSRF-Token`), `401`, `503`; `404` when grants are off |
| `DELETE /api/v1/grants/{grant_id}` | Disconnects a grant: deletes the stored credential and what the sources fetched, and asks EVE to revoke it. | `204` | `404 not_found` (someone else's, unknown or malformed id; nothing changes), `403`, `401`, `503`; `404` when grants are off |
| `GET /api/v1/stock` | The workspace's stock: lines (one per source, place and item, with the categories, reserved, available, shortfall and change), the snapshots read, the manual entries and the floors (P03, [ADR 0030](../adr/0030-inventory-and-reservations.md)). | `200` JSON | `401`, `503`; `404 not_found` when inventory is off |
| `POST /api/v1/stock/manual` | Adds manual stock. Body `{"location_id": "…", "type_id": 34, "quantity": 100}`. | `200` the entry | `400 rejected` (with a fixed `message`), `400 bad_request`, `409 conflict` (the place and item already exist), `403`, `401`, `503` |
| `PUT /api/v1/stock/manual/{id}` | Sets the quantity of an entry. Body `{"quantity": 5, "version": 1}`. | `200` the entry | `409 conflict` (stale version), `404` (unknown, malformed or foreign id), `400`, `403`, `401`, `503` |
| `DELETE /api/v1/stock/manual/{id}?version=N` | Removes an entry. | `204` | as above |
| `PUT /api/v1/stock/aliases/{location_id}` and `DELETE …` | Gives a place a private name (1 to 60 characters), or removes it. Body `{"alias": "…"}`. | `204` | `400 rejected`, `404`, `403`, `401`, `503` |
| `PUT /api/v1/stock/floors/{type_id}` and `DELETE …` | Keeps back a quantity of an item (`{"quantity": 100}`), or removes the floor. | `204` | `400 rejected`, `404`, `403`, `401`, `503` |
| `GET /api/v1/obligations` | The workspace's obligations, import records and switches: `obligations`, `sources`, `imports_enabled`, `reminders_enabled` and `committed_volume_micro_m3`. | `200` | `401`, `404` (module off), `503` |
| `POST /api/v1/obligations/manual` | Adds a manual obligation. Body `{"kind": "courier" or "item_exchange", "title", "start_location_id", "end_location_id", "isk_in", "isk_out", "collateral", "volume_m3", "expires_at_unix_ms", "items": [{"type_id", "quantity", "give"}]}`; ISK and ids are text, unknown fields are refused. | `200` the obligation | `400 rejected` (with a fixed `message`), `400 bad_request`, `403`, `401`, `404`, `503` |
| `PUT /api/v1/obligations/{id}` | Sets a manual entry's status. Body `{"status": "open" or "done" or "cancelled", "version": 1}`. | `204` | `409 conflict` (stale version), `404` (unknown, imported, malformed or foreign id), `400`, `403`, `401`, `503` |
| `DELETE /api/v1/obligations/{id}?version=N` | Removes a manual entry. | `204` | as above |
| `POST /api/v1/obligations/{id}/acknowledge` | Marks a settled contract as reviewed at the version the player saw. Body `{"version": 3}`. Moves no goods or ISK. | `204` | `409 conflict`, `400 rejected` (the contract is not settled), `404`, `403`, `401`, `503` |
| `/api/v1/monitoring/…` | Private monitoring API; not part of the browser API and not mounted without an administrator authorizer. See [monitoring API](../operations/monitoring-api.md). | | `404 not_found` JSON while unmounted |
| any other `/api/…` | Reserved. | | `404 not_found` JSON |

`GET /api/v1/me` returns:
```json
{
  "workspace": { "id": "0123456789abcdef0123456789abcdef", "created_at_unix_ms": "1765000000000" },
  "characters": [ { "id": "2112625428", "name": "Test Pilot", "primary": true } ],
  "discord_connected": false,
  "csrf_token": "…64 hex characters…",
  "modules": {
    "grants": false,
    "inventory": false,
    "contracts": false,
    "logistics": false,
    "finance": false,
    "today": false,
    "industry": false,
    "colonies": false,
    "planning": false
  }
}
```
`GET /api/v1/dashboard` returns `{"discord": null}` for a workspace without Discord, otherwise:
```json
{
  "discord": {
    "consent_at_unix_ms": "1765000000000",
    "delivery": "needs_attention",
    "delivery_reason": "blocked",
    "active_alerts": 4
  }
}
```
`consent_at_unix_ms` is `null` until the user confirms notifications with `/eve-test-notification`. `delivery` is `unknown`, `ok` or `needs_attention`; `delivery_reason` is `app_uninstalled`, `blocked` or `other` only with `needs_attention`. `active_alerts` is `null` when the alert module cannot be read (the page says "unavailable", never zero). The Discord user id is never returned. The data comes from the actor's own workspace only; a workspace id cannot be supplied.

`GET /api/v1/grants` returns the features that can be offered and the workspace's own grants. No token, ciphertext, key id or owner hash is ever part of it:
```json
{
  "offers": [ { "id": "assets", "scopes": ["esi-assets.read_assets.v1"] } ],
  "grants": [
    {
      "id": "0123456789abcdef0123456789abcdef",
      "character_id": "2112625428",
      "scopes": ["esi-assets.read_assets.v1"],
      "features": ["assets"],
      "status": "active",
      "sources": [
        { "source": "assets", "last_complete_at_unix_ms": "1765000000000", "next_eligible_at_unix_ms": null, "state": "ok" }
      ]
    }
  ]
}
```
`status` is `active` or `needs_reauth` (the player must reconnect). A source `state` is `ok`, `stale`, `rate_limited`, `reauth_required` or `upstream_error`; `last_complete_at_unix_ms` stays the last data that was fully committed, so a failing sync never shows as fresh. The production feature list holds `assets` when inventory is on (P03) and is empty otherwise, so `offers` is `[]` without it. A grant id names a row and grants nothing: every use is checked against the workspace of the session, and an id of another workspace answers exactly like an unknown one. The consent callback is the shared one: its state carries the prefix `g1.`, the browser must still hold the session of the workspace that started the consent, and success redirects to `/app/`.

| `GET /api/v1/trips` | The workspace's trips with phase, units still to collect and units in custody (P05, [ADR 0032](../adr/0032-trips-and-custody.md)). | `200` JSON | `404 not_found` (logistics off), `401`, `503` |
| `POST /api/v1/trips` | Creates a trip. Body `{"name", "origin", "destination"}`. | `200` the trip | `400 rejected`, `409 paused`, `403`, `401`, `404` |
| `GET /api/v1/trips/{id}` | One trip with holds, lines, exit report, custody history and `dispatch_enabled`. | `200` JSON | `404` (unknown, malformed or foreign id), `401` |
| `PUT /api/v1/trips/{id}` | Edits the header and route notes. Body names the `version` it was based on. | `200` the trip | `409 conflict`, `400 rejected`, `404`, `403` |
| `POST /api/v1/trips/{id}/holds` and `DELETE …/holds/{hold}?version=N` | Adds a hold (`name`, `capacity_m3` as typed digits with up to six decimals, optional `accepted` type ids) or removes one. | `200` the trip | `409`, `400 rejected`, `404`, `403` |
| `PUT /api/v1/trips/{id}/exit` | Reports the exit: `label`, `kind` (`gate` or `wormhole`) and `version`. | `200` the trip | as above |
| `POST /api/v1/trips/{id}/lines` and `DELETE …/lines/{line}?version=N` | Adds a line (`leg`, `hold_id`, `type_id`, `quantity`, `source` for an outbound line, `requirement_ref`, optional `value_limit_hundredths`) or removes one that was not collected. | `200` the trip | `422 does_not_fit` (`fits`), `422 blocked`, `409 paused`, `409 conflict`, `400 rejected`, `404`, `403` |
| `POST /api/v1/trips/{id}/allocate` | Reserves the stock of every outbound line. Repeating it changes nothing. | `200` the trip | `422 insufficient` (`available`), `422 blocked` (stale exit), `409 paused`, `409 conflict`, `503` |
| `POST /api/v1/trips/{id}/cancel` | Cancels the trip, releasing uncollected reservations. Collected goods stay in custody. | `200` the trip | `409 conflict`, `404`, `403` |
| `GET /api/v1/trips/{id}/suggestions` | Stock available at the origin that fits the holds. Read-only. | `200` JSON | `404`, `401` |
| `POST /api/v1/trip-lines/{line}/collect`, `…/deliver`, `…/resolve` | Confirms a step as totals: `{"expected": P, "target": T}`, plus `"lost": true\|false` for `resolve`. `expected` is the total the caller saw. | `200` the trip | `409 conflict` (the line is at neither P nor T), `422 blocked`, `400 rejected`, `404`, `403` |
The Go backend decodes trip bodies strictly: a field the route does not know is `400 bad_request`, where the Rust backend ignored it. A paused dispatch (`LOGISTICS__DISPATCH_ENABLED=false`) refuses creating a trip, adding a line and allocating with `409 paused`; reading, collecting, delivering and cancelling stay open.

Ids are strings and the timestamp is UTC unix milliseconds as a string. The owner claim, the Discord user id and the session token are never returned. Errors are `{"error": "<code>"}` with the codes above and no other text, except `rejected` from the grants routes, which adds `message`: one fixed, user-safe sentence.

### Stock (P03)
The stock routes exist only when `INVENTORY__ENABLED=true`; otherwise they answer `404 not_found` like any unknown path. Every route takes the workspace from the session. Ids of places are strings (they exceed JavaScript's safe integer range), manual entry ids are 32 lowercase hexadecimal characters, and anything else answers `404`. A `message` on `rejected` is one fixed, user-safe sentence. `GET /api/v1/stock` returns `lines`, `snapshots`, `manual`, `floors` and `reservations_enabled`; a line's `source` is `character` or `manual`, its `location_class` is `station`, `solar_system`, `other` or `missing`, and `eligible_change` and `eligible_volume_micro_m3` are `null` when unknown. A line with `unresolved` above zero is never counted in `available`. The browser section for it is described in [frontend](../development/frontend.md).

### Obligations (P04)
The obligation routes exist only when `CONTRACTS__ENABLED=true`; otherwise they answer `404 not_found` like any unknown path. Every route takes the workspace from the session. Obligation ids are 32 lowercase hexadecimal characters and anything else answers `404`. ISK is integer hundredths as text, volumes are micro cubic metres as text, ids and times are text (`*_unix_ms`), and quantities and versions are numbers. An obligation carries `origin` (`esi` or `manual`), `kind`, `role` (`issuer`, `assignee`, `acceptor` or `null`), `phase` (`open`, `expired`, `in_progress`, `overdue`, `settled`, `closed`), `items_state`, its `items`, an `appraisal` (or `null` with an `appraisal_note` that says why: `hidden`, `sealed`, `pending`, `none`, `not_open`), `stock` (what the character's stock could hand over of requested items, `available` `null` when unknown), `evidence_conflict`, `vanished`, `reconciliation` and `version`. An appraisal line has a `status` (`priced`, `partial`, `stale`, `no_orders`, `not_collected`, `unknown_location`, `unpriced`) and `net_estimate` is `null` unless every line is fully priced from fresh data. Only manual entries can be changed or removed; imported ones answer `404` to those routes. Nothing here moves items or ISK. The browser section for it is described in [frontend](../development/frontend.md).

### Finance (P09)
The finance routes exist only when `FINANCE__ENABLED=true`; otherwise they answer `404 not_found`. Every route takes the workspace from the session; changes need the usual origin and anti-forgery token. Record ids are 32 lowercase hexadecimal characters and anything else answers `404`. ISK is integer hundredths as text, quantities, ids and times are text (`*_unix_ms`), versions are numbers. `GET /api/v1/finance` returns `sales`, `lots`, `transfers`, `sources`, `realized_total`, `unresolved_gross`, `unresolved_sales`, `unsold_cost`, `unsold_cost_unknown_quantity` and `imports_enabled`. A sale has `status` `realized` (with `profit`) or `unresolved` with a `reason`: `basis_unknown`, `fees_unreconciled` or `journal_mismatch`; `fees` is `null` until confirmed. `POST /api/v1/finance/lots`, `/sales` and `/transfers` add a record and answer `{"id"}`. `PUT /api/v1/finance/{lots|sales}/{id}/category` sets the activity (`unclassified`, `gas`, `pi`, `manufacturing`, `ratting`, `hauling`, `trading`, `other`); `PUT /api/v1/finance/sales/{id}/fees` enters the fees of a sale; both take the `version` the player saw and answer `204`, or `409` when the record changed. `DELETE /api/v1/finance/{lots|sales|transfers}/{id}` removes a manual record; an imported one answers `400` with a fixed message. A refused value answers `400` with `{"error":"rejected","message"}`, one of the module's fixed sentences. Nothing here moves ISK or goods. [ADR 0036](../adr/0036-finance.md).

### Trips (P05)
The trip routes exist only when `LOGISTICS__ENABLED=true`; otherwise they answer `404 not_found` like any unknown path. Every route takes the workspace from the session; trip, hold and line ids are 32 lowercase hexadecimal characters and anything else answers `404`, as does an id from another workspace. Volumes, place ids and character ids are strings. A confirmation is a pair of totals, so a second click, a second tab or the same step confirmed in Discord answers `200` with the same state; a line at some other total answers `409 conflict` and the client reloads. `paused` is `409` and means dispatch is switched off; reading, collecting, delivering, resolving and cancelling still work. A `message` on `rejected` or `blocked` is one fixed, user-safe sentence. The browser section for it is described in [frontend](../development/frontend.md).

### Today (L02)
`GET /api/v1/today` always exists; the sources inside it appear only for modules that are switched on. It returns `items` (each shown to the player), `snoozed` and `sources`. An item has `key`, `source`, `band` (`needs_now`, `blocked` or `worth_a_look`), `title`, `detail` (or `null`), `link` (a path under `/app/`), `due_unix_ms` and `observed_at_unix_ms` (text or `null`). Items are ordered by band, then due time (none last), then kind, then key. A source is `ok` or `unavailable`; an unavailable one is named and its items are missing, and a module that is off is omitted. `PUT /api/v1/today/snoozes/{key}` snoozes an item and `DELETE` shows it again; both answer `200` with `{}`, need the usual origin and anti-forgery token, answer `404` for a key that is not currently listed in this workspace (a foreign key is indistinguishable from an unknown one) and `409 too_many` past 200 snoozes. A snooze stays until the evidence behind the item changes, and is dropped once the source answers without the key. Items come from [ADR 0039](../adr/0039-today-attention-port.md): extractor expiry and flags, contract deadlines and reviews, trip custody, finished jobs not yet delivered, planning exceptions and EVE sync problems. Reading Today refreshes planning goals, which is an idempotent write.

### Industry, colonies and planning (L02)
`GET /api/v1/industry`, `/colonies` and `/planning` answer `404 not_found` when their module is off, take the workspace from the session and answer `404` for an id from another workspace. Ids and large numbers are text, times are `*_unix_ms` text, and an unknown amount is `null`, never `0`. `POST /api/v1/industry/plans/{id}/deliver` takes `{"quantity"}` and `POST /api/v1/planning/goals/{goal}/lines/{line}/replan` takes `{"version","policy":"wait"|"buy"}`; both need the origin and token and answer `200` with the updated plan or goal, `400` with a fixed `message`, or `409` when the record changed. Each line of a goal also has `to_build` (text): for a line whose policy is `build` it is what the child goal still has to make, and `0` for every other line; `needed_now + expected_locally + still_to_buy + to_build = quantity` ([ADR 0046](../adr/0046-build-tree-on-the-planning-module.md)). The build planner routes are below. Nothing else is writable from the browser yet; the console ports have more actions (see the open questions in the [L02 design](../superpowers/specs/2026-12-23-l02-today-page-design.md)).

### Build planner (L03, T8)
Routes of [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md), mounted with the planning module (`404` when it is off). Every route needs the session and every write also the origin and anti-forgery token. The workspace is the session's: no request member names one, a tree id of another workspace answers `404 not_found` exactly like one that never existed, and an unknown member in a body is `400 bad_request`. A tree id is 32 lowercase hexadecimal characters; anything else is `404`. Ids of places and hubs, quantities and money (hundredths of ISK) are text; type ids, tree and trip versions and counts of units in a request are numbers. A source is `manual` or `character:<id>`. An unknown amount is `null` or a figure with `state: "unknown"`, never `0`.

| Route | Body or query | Answer |
|---|---|---|
| `POST /api/v1/planning/trees/preview` | `{root_type_id, units, source, location_id, build_all?, build?[]}` | `200` tree with `id` and `version` `null`; writes nothing |
| `POST /api/v1/planning/trees` | same | `201` tree; creates one goal per built part and holds the markets |
| `GET /api/v1/planning/trees` | | `200 {trees:[{id,root_type_id,units,source,location_id,state,version,goals,created_at_unix_ms,updated_at_unix_ms}]}`: the workspace's trees, newest first, at most 50 (cancelled trees are kept); headers only, no price or stock, so it never reads another module. `state` is `active` or `cancelled`; `goals` counts the goals the tree made |
| `GET /api/v1/planning/trees/{tree}` | | `200` tree, refreshed and priced again |
| `PUT /api/v1/planning/trees/{tree}/nodes/{node}/mode` | `{version, mode: "build"\|"buy"}` | `200` tree after the flip |
| `PUT /api/v1/planning/trees/{tree}/nodes/{node}/pick` | `{version, source, location_id}` | `200` tree with the stock group the pilot chose |
| `DELETE /api/v1/planning/trees/{tree}/nodes/{node}/pick?version=N` | | `200` tree with the automatic pick again |
| `POST /api/v1/planning/trees/{tree}/nodes/{node}/accept` | `{trip, trip_version, hold?}` | `200` tree; commits the purchase and puts one return line on the trip, once however often it is repeated |
| `POST /api/v1/planning/trees/{tree}/cancel` | `{version}` | `200` tree, cancelled |
| `GET /api/v1/planning/open-trips` | | `200 {trips:[{id,name,version,origin,destination,updated_at_unix_ms,holds:[{id,name,capacity_micro_m3,specialised,accepted[]}]}]}`: trips that take a return line |
| `GET /api/v1/planning/names` | `types`, `stations`, `regions`: each a comma separated list of decimal ids | `200 {types:{"34":"Tritanium","35":null}, stations:{...}, regions:{...}}`: every asked id is a key; an id the catalog does not know is `null`, never an error. At most 100 distinct ids over the three lists together; an id that is not a plain decimal that fits (types and regions 32 bits), a repeated or empty parameter, or more than 100 ids is `400 bad_request`. Nothing asked is `200` with three empty objects |
| `GET /api/v1/planning/names/search` | `kind` (`type` or `station`), `q`, `limit?` (1 to 25, default 10) | `200 {hits:[{id,name}]}`: `type` finds marketable items, `station` finds NPC stations; the id is text for both; prefix matches first, a typed `%` or `_` matches itself; blank `q` is `{hits:[]}`; `q` over 64 characters, another `kind` or a bad `limit` is `400 bad_request` |
| `GET /api/v1/planning/settings` | | `200 {hubs[], valuation_hub, hauling_rate, facility_profile, facility_profiles[]}` |
| `PUT /api/v1/planning/settings` | `{hubs[], valuation_hub, hauling_rate?, facility_profile?}` | `200` the saved settings |

A tree is `{id, version, root_type_id, units, source, location_id, nodes[]}`; `version` is the number a write must send back. A node is `{type_id, depth, quantity, mode, buildable, reason, runs, surplus, inputs[{type_id,need}], goal_id, position, stock{picks[]}, committed_not_on_trip, build, offers[], verdict, seconds}`. `position` is `null` for the root and in a preview, else `{received, needed_now, expected_locally, still_to_buy, to_build}`. A pick is `{source, location_id, free, units, counts, override}`; only the build location's group `counts` as needed now, other groups are advice. `build` and each offer's `buy` are figures: `{state: "unknown"|"partial"|"complete", total, priced, unpriced, fresh, reasons[]}`. Only a complete figure has a `total`; a partial one has the priced part in `priced` and the unpriced units in `unpriced`; an unknown one has neither. `reasons` are `no_price`, `price_stale`, `ladder_too_short`, `no_hub`, `too_large`, `no_facility_profile`, `no_cost_index`, `no_recipe` or `no_blueprint`. An offer is `{hub_id, buy, units_offered, hauling_counted, observed_at_unix_ms, freshness: "fresh"|"stale"|"unavailable", age_seconds}`. A `verdict` is `{mark: "build"|"buy"|null, hub_id, blocks[{side, hub_id, why}]}`: a mark is given only when both sides are complete and fresh, and `blocks` names every figure left out of the ranking (`unknown`, `partial`, `stale`, `no_hub`). `GET settings` for a workspace with no saved settings has no hubs (the first read makes the five trade hubs when the static data names them), `valuation_hub` `null` and `facility_profile` `null`; `facility_profiles` lists the names of the workspace's own industry profiles, the only values `facility_profile` can take. Saving a profile that is not one of them is `400 rejected`. A settings save replaces all of the settings: a body without `facility_profile` (or with `null`) clears it.

Errors have stable codes: `400 bad_request` (malformed), `400 rejected` with a fixed `message`, `400 tree_limit` with `limit` (`depth`, `nodes`, `build_nodes` or `inputs`), `400 tree_cycle`, `400 too_large`, `400 invalid_tree`; `404 not_found`; `409 conflict` (the tree or trip changed), `409 plan_started` (a part's industry plan is running, so the goal behind it is not dropped), `409 suggestions_off`, `409 dispatch_paused`; `503 unavailable`. No answer carries a cause, a table name or a type id.

The two name routes serve the build planner page, which shows a name with its id as secondary text. They read the static data catalog (`market_data_types`, `market_data_stations`, `market_data_regions`) through a port that planning's web adapter defines and `internal/app` adapts; they need the session but no token (reads) and touch no workspace data. Station names in the catalog are `system - owner` (for example `Jita - Caldari Navy Assembly Plant`), not the in-game orbit name; two stations can share a name, so the id is always sent. Structures are not in the catalog and answer `null`. A catalog read that fails is `503 unavailable` with no cause.

### Profit finder (L04, T8)
Routes of [ADR 0047](../adr/0047-profit-finder.md), mounted with the planning module (`404` when it is off). The rules of the build planner routes hold: every route needs the session, every write also the origin and token, the workspace is the session's, an unknown member in a body is `400 bad_request`, a product that is not one of this workspace's rows is `404 not_found`. Type ids in a path or body are plain decimal numbers of 1 to 32 bits (a path id that is not is `400 bad_request`). ISK is integer hundredths as text, with a minus sign where a result can be a loss; an unknown figure is `null` or a figure with `state: "unknown"`, never `0`; hub and place ids are text. Only the settings carry a version: the lists (watch, hidden, dismissed) are sets that a write adds to or removes from, so two writes cannot overwrite each other.

| Route | Body or query | Answer |
|---|---|---|
| `GET /api/v1/planning/profit` | `objective?` (`profit_per_hour`, `margin`, `profit_per_m3`, `batch_profit`), `basis?` (`instant`, `listed`): a view for this read that saves nothing; each at most once | `200 {configured, formula, label, objective, basis, markets, markets_limit, products_limit, ranked[], unranked[], dismissed[]}`. `configured` is `false` until a hub is chosen, and then nothing is evaluated. `ranked` is best first; `unranked` is in group order (`cannot_tell`, `stale`, `partial`, `waiting`, `loses`, `filtered`, `not_evaluated`), each row naming its `reasons`; `dismissed` holds the rows the pilot dismissed and whose evidence has not changed |
| `GET /api/v1/planning/profit/{product}` | | `200` one row in full: the list fields plus `lines[]` (each material: `need`, `from_stock`, the `stock`, `buy` and `cost` figures, `has_recipe`), `hubs[]` (every hub on both bases with its profit), `realized` (the last resolved sale of the item from finance, or `null`) and `last_seen` (what the pilot last saw, or `null`; the page computes the change). `400 rejected` ("Choose a hub first.") before a hub is set |
| `GET /api/v1/planning/profit/settings` | | `200 {objective, basis, batch_runs, hubs[], valuation_hub, build:{source,location_id}\|null, facility_profile, min_margin_bp, exposure_cap, fee_character_id, version, facility_profiles[], watchlist[], hidden[]}`: `fee_character_id` is the character whose skills price a watchlist row the pilot does not own, or `null` for the default (ADR 0047, amendment T11). A workspace that never saved reads the defaults at version 0 with no hub. `facility_profiles` are the names the setting can take. Hubs are chosen with the existing station search (`/api/v1/planning/names/search`) |
| `PUT /api/v1/planning/profit/settings` | every member: `{objective, basis, batch_runs, hubs[], version}`, and `valuation_hub`, `build`, `facility_profile`, `min_margin_bp`, `exposure_cap`, `fee_character_id` (each `null` or left out when not set; a character id as text, more than zero) | `200` the saved settings at the new version; `400 rejected` with a fixed message for an unknown hub, a profile the workspace does not have, three hubs exceeded or a value out of range; `409 conflict` for a stale `version` (0 when nothing is saved) |
| `POST /api/v1/planning/profit/watch` | `{product_id, assumed_me?, assumed_te?}` (0 and 0 when left out) | `200 {watchlist[], hidden[]}`; `400 invalid_watch` with a fixed `message` for an item with no manufacturing recipe or an efficiency out of range (ME 0 to 10, TE 0 to 20); `409 profit_limit` at 50 items |
| `DELETE /api/v1/planning/profit/watch/{product}` | | `200 {watchlist[], hidden[]}`; an item that is not listed is not an error |
| `POST /api/v1/planning/profit/hidden` | `{blueprint_id}` | `200 {watchlist[], hidden[]}`; `409 profit_limit` at 500 blueprints |
| `DELETE /api/v1/planning/profit/hidden/{blueprint}` | | `200 {watchlist[], hidden[]}` |
| `POST /api/v1/planning/profit/dismissed` | `{product_id}` | `200 {}`; `404` for a product that is not a row of this workspace; `400 rejected` for a row that was not evaluated |
| `DELETE /api/v1/planning/profit/dismissed/{product}` | | `200 {}`; restoring one that is not dismissed is not an error |
| `POST /api/v1/planning/profit/{product}/seen` | | `200 {recorded}`; the page sends it after rendering. It writes at most once an hour per product and says whether it did; `404` for a product that is not a row |

The dismiss and restore routes are `/profit/dismissed` and `/profit/dismissed/{product}`, not `/profit/{product}/dismiss` as the design sketched: `DELETE /profit/{product}/dismiss` and `DELETE /profit/watch/{product}` both match `/profit/watch/dismiss`, which the router refuses.

**The formula label.** Every row, in the list and in the detail, carries `formula` (`not_yet_checked` or `checked`) and `label` (the text `formula not yet checked in game` until the owner's comparison with the game is recorded, and empty after it), and so does the list. They come from the server on every row so that no client can drop them; the finder has no switch of its own. A row also carries `quality` (`complete`, `stale`, `partial`, `unknown`), `outlier`, its `group`, and the figures `profit_per_hour`, `margin_bp` and `profit_per_m3` (each `{value, reason}` with a rounded-down integer as text, or `null` and the reason it is unknown). `rank_value` is the objective's figure of a ranked row and `null` for any other.

Errors are the build planner's plus `409 profit_limit` (a list is full) and `400 invalid_watch`; none carries a cause. A neighbour that cannot answer is `503 unavailable`.

## Cookies
| Cookie (https / plain http) | Holds | Lifetime |
|---|---|---|
| `__Host-eve_session` / `eve_session` | The session token (256 random bits; only its digest is stored) | `WEB__SESSION_TTL_SECS`, absolute |
| `__Host-eve_login` / `eve_login` | The browser binding of one sign-in attempt | `SECURITY__OAUTH_STATE_TTL_SECS`; cleared by the callback whatever the outcome |

Both are `Path=/; HttpOnly; SameSite=Lax`, host-only (no `Domain`), and `Secure` over https. `Lax` is required: EVE's redirect back is a cross-site top-level navigation and must carry the login cookie. Plain http (no `Secure`, no `__Host-` prefix) exists for local development only; production configuration rejects an http public URL.

## Request rules
- **Credential:** the session cookie only. No token in a URL, header or body, ever.
- **Origin and anti-forgery:** every state-changing request (`POST`, `PUT` and `DELETE`) must send an `Origin` equal to the public origin and `X-CSRF-Token` equal to the `csrf_token` from `/api/v1/me`. The token is derived from the session cookie, so it needs no storage and another site cannot read it.
- **Caching:** every `/api` response, errors and fallbacks included, carries `Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`. Redirects and cookies of the callback are `no-store` too.
- **Isolation:** the actor is the workspace of the session. Nothing in a path, query or body selects another workspace; there is no route that takes a workspace id.

## Web shell under `/app/`
`apps/web` (Vite, React, TypeScript, pnpm pinned by `packageManager`, committed `pnpm-lock.yaml`) builds to static files. The container image builds it in a Node stage and copies only `dist` to `/app/web`; there is no Node process at runtime. With web enabled the companion loads `EVE_COMPANION__WEB__ASSETS_DIR` (default `web`) into memory at start and fails start-up when the directory or its `index.html` is missing.

| Request | Answer |
|---|---|
| `GET /app`, `/app/` | the shell (`no-cache`) |
| `GET /app/assets/<hashed file>` | the file, `public, max-age=31536000, immutable` |
| `GET /app/<other path without an extension>` | the shell, so a reload of a direct path works; the shell itself shows "Page not found" for unknown paths |
| `GET /app/<missing file or anything under assets/>` | `404`, never the shell |
| non-`GET` under `/app` | `405` |
| anything outside `/app` and `/api` | not served |

Files are looked up by exact relative path in memory, so no request reads the file system; symbolic links are ignored at load and the site is limited to 500 files and 8 MiB. Every response has `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and `X-Frame-Options: DENY`; the shell adds `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'` (no inline script or style, no external origin). `/api/...` is routed first, so an unknown API path stays a JSON 404. The EVE redirect path may not be `/app` or under `/app/`.

The shell calls only `GET /api/v1/me`, `GET /api/v1/dashboard` and `POST /api/v1/session/logout`, and starts sign-in with a plain link to `/api/v1/session/login?return=<path>`. It shows loading, signed-out (with a notice after sign-out or an ended session), signed-in (characters, primary marker, Discord connected or not with how to connect it, notification consent, delivery health, active alert count, sign out; the Discord details load after the workspace and a failure shows a notice without hiding it) and unavailable (retry) states, and a not-found page. Focus moves to the page heading when the view changes; there is a skip link. The anti-forgery token stays in memory and is never rendered or stored.

## Discord handoff
The private Discord command `/eve-dashboard` ([Discord integration](discord.md#account-commands-module-accounts)) replies with `<public origin>/app/`. The address carries no credential, so a forwarded or leaked link lets nobody in: the browser still needs its own EVE sign-in and session cookie. The command exists only when web is enabled.

## Rate limits on sign-in starts
`GET /api/v1/session/login` writes one state entry to Redis, so it is limited twice: per client address (`WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE`, default 20; Redis counters in fixed one-minute windows taken from the injected clock, expiring after two minutes) and globally (60 a minute, in memory). The address check comes first, so an address that is refused does not use up the global budget. Both answer `429`. IPv6 clients count by /64 network. The address is the connection's peer address; `X-Forwarded-For` is read only when the peer is listed in `WEB__TRUSTED_PROXIES` (default: none), from the right, skipping listed proxies ([configuration](../operations/configuration.md), [deployment](../operations/deployment.md#client-addresses-behind-a-proxy)). The address only selects a counter: it is never stored, logged, or used for identity. If Redis cannot count, the start is refused (`500`) instead of skipping the limit; the state store behind it would be down too. Redis loss resets the counts. Not limited: the callback and the authenticated routes (a session is required; the callback consumes a one-time state).

## Not in P01
Creating or changing alerts, preferences and any other write from the web (later phases). The alert count is requested from the alert module by workspace (`kernel::ActiveAlertCount`); the composition root answers it with the active alerts of the Discord user attached to the workspace, because market alerts themselves are not rekeyed to workspaces yet, so a workspace without Discord has none. Nothing else is left out of the rate limits: see below.
