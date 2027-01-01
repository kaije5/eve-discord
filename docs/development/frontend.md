# Frontend

Authoritative source for how the web app in `apps/web` is built: structure, state, data access, styling, accessibility and tests. Visual rules (colours, type, layout, the line diagram) are in [DESIGN.md](../../DESIGN.md); product context is in [PRODUCT.md](../../PRODUCT.md); the HTTP contract is in [web API](../integrations/web-api.md). Decisions: [ADR 0027](../adr/0027-companion-web-and-discord.md), [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md).

## Stack and boundaries

- React 19 + TypeScript (strict), built by Vite into `apps/web/dist`. pnpm, version pinned in `package.json` (`packageManager`), lockfile committed, `pnpm install --frozen-lockfile` everywhere.
- Build-only Node. The Go backend (`backend/internal/platform/webassets`) serves the built files under `/app/`; there is no Node server, no SSR and no second runtime.
- The app talks only to its own origin: `/api/v1/*` and `/auth/*`. No third-party scripts, fonts, analytics or CDNs.
- New runtime dependencies need a reason recorded in the change (what it replaces, bundle cost, licence). Prefer the platform and React over a library. No UI kit or CSS framework: components follow DESIGN.md.
- Approved TanStack runtime modules (all MIT-licensed, pinned in `apps/web/package.json`):
  - `@tanstack/react-table`: powers `DataTable` with accessible sorting (`aria-sort`), global filtering, and pagination across Settings, Stock, Obligations, Trips, and Finance.
  - `@tanstack/react-query`: manages `/api/v1/*` server-state caching, deduplication, invalidation after mutations, and sign-out cancellation across routes.
  - `@tanstack/react-router`: provides type-safe client-side routing under `/app` (`/settings`, `/logistics/stock`, `/logistics/obligations`, `/logistics/trips`, `/finance`) with memory history for unit tests.

## Content security policy

The shell is served with `default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'`.

- No inline `<script>` or `<style>`, no `style="…"` in HTML, no `eval`. React's `style` prop is allowed (set through the DOM, not markup) but use classes first.
- Fonts are files under `apps/web` loaded with `@font-face`.
- Character portraits and item icons from `images.evetech.net` are permitted by product decision but **blocked by the current `img-src`**. The first change that shows them adds exactly `https://images.evetech.net` to `img-src` in `web_assets.rs`, with its test, and updates this section.

## Structure

```
apps/web/src/
  main.tsx            entry: mounts <App path=…/>
  App.tsx             shell: skip link, nav, routing by path, focus management
  api.ts              the only module that calls fetch; typed results
  styles/             tokens.css (DESIGN.md values as custom properties), base.css, one file per component family
  components/         shared presentational components (Button, LineDiagram, StatusChip, DataTable…)
  features/<module>/  one folder per product module (workspace, inventory, contracts, trips, alerts)
```

Implemented: `styles/` (tokens, base, shell, button, components), `components/` (`Shell`, `Button`/`ButtonLink`, `StatusChip`, `Notice`, `DataTable`, `StatusList`) and `fonts/`. Not yet created, because no P01 screen needs them: `features/<module>/` (the P01 workspace and sign-in views stay in `App.tsx` until the first new view lands) and the line diagram component. `public/` holds the favicon files, copied to the site root by Vite (so `/app/favicon.svg`).

P03 adds `Stock.tsx` beside `Grants.tsx` (a panel, not yet a feature folder: it has no route of its own). It renders nothing when `/api/v1/stock` answers `404` (inventory off), validates the response in `api.ts`, shows asset age per character, names whose stock each row is (a character or manual), keeps the Reserved column and shortfall words visible while any line has a hold even if new reservations are switched off, and writes words ("Short by 500", "40 unresolved") next to every figure that needs attention. Forms validate whole numbers in the browser and show the server's fixed `message` for a rejection; a `409` reloads the list and resets the row, because each manual row is keyed by its id and version. A wide table is wrapped with `scrollable` on `DataTable` so keyboard users can scroll it (axe `scrollable-region-focusable`). Manual entry takes numeric ids because the API has no item search yet; see the limitations in the [project status](../project-status.md).

P04 adds `Obligations.tsx` the same way: a panel that renders nothing when `/api/v1/obligations` answers `404` (module off), validates the response in `api.ts`, and writes words next to every figure that needs attention: the phase ("Expired", "Overdue"), partial and uncollected prices ("Priced 30 of 100", "Market not collected yet"), "No estimate" unless the server gives one, hidden and sealed contents, a contract EVE no longer lists, disagreeing acceptance records and the review step. ISK arrives as integer hundredths text and is formatted with `BigInt`, never a float. Its copy always says that nothing is transferred for you. Buttons that shorten a longer accessible name keep the visible word inside the name (axe `label-content-name-mismatch`).

P05 adds `Trips.tsx` beside `Stock.tsx`, again a panel and not a feature folder. It renders nothing when `/api/v1/trips` answers `404` (logistics off), validates the response in `api.ts`, and shows loading, empty, unavailable and signed-out states (a refresh that fails never hides a trip already on screen). A trip opens as a detail view: phase and route, the exit report with a *Stale* chip and a sentence when it is stale, holds with capacity used per leg, the outbound manifest, a return shopping list grouped by item with each demand listed and a read-only copyable text box, the custody history with the channel of each step, and a two-step cancel. A pause notice explains that dispatch is switched off and hides the forms that need it. Collect and deliver send totals with the total the page saw; a `409` reloads the trip and says it changed here or in Discord. Quantities are validated in the browser as whole numbers within bounds, and the server's `does_not_fit` and `insufficient` answers are shown as numbers ("Only 12 fit in that hold on this leg."). Not in the page yet: the suggestions list and editing the header or route notes (the API supports both). Outbound lines can draw from manual stock or a linked character’s synced stock. Uncollected return lines can be removed, and held return cargo can be delivered, returned or marked lost. Cancellation hides collection and keeps custody actions available. Tests: `Trips.test.tsx`, `e2e/trips.spec.ts` (axe at 1280 and 375, keyboard use, no horizontal scroll, the token and totals sent).

P09 adds `Finance.tsx` beside `Trips.tsx` and mounts it at `/finance` from the top menubar and mobile navigation drawer. It handles `FINANCE__ENABLED=false` (either `me.modules.finance === false` or a `404` from `/api/v1/finance`) with a clear status notice on the dedicated page (and renders nothing when embedded), validates the full `/api/v1/finance` overview in `api.ts`, and formats ISK hundredths and large integer quantities with `BigInt` rather than floats. Realized sales (`status: "realized"` with `profit`) are separated from unresolved sales (`basis_unknown`, `fees_unreconciled`, `journal_mismatch`), so unknown cost basis or unconfirmed fees are never presented as profit. The page displays wallet import status (`sources` and `imports_enabled`), marks manual vs. wallet-imported rows, supports adding manual purchases, sales and transfers, entering/updating sale fees and classifying activity categories with optimistic `version` and `409` conflict reload, and two-step deletion of manual records only. Tests: `Finance.test.tsx`, `api.test.ts`, and `e2e/finance.spec.ts` (axe at 1280 and 375, keyboard navigation, heading focus, no horizontal scroll, CSRF token and `409` conflict handling).

- A feature folder mirrors a backend module. Features may import `components/` and `api.ts`, never another feature, matching the module rule in `AGENTS.md`.
- Components are function components with typed props. No class components, no default exports.
- Routing is path-based under `/app/` using `@tanstack/react-router` (`basepath: "/app"`): `/` renders Today; `/industry`, `/colonies` and `/planning` render the Production pages from the `Production` submenu; `/settings` renders Settings (grouped by category, below); `/logistics/stock`, `/logistics/obligations`, and `/logistics/trips` render dedicated Logistics sub-pages accessible from the `Logistics` submenu; `/finance` renders Finance. Each module page displays a clear notice when its backend module is switched off (`ResultGate`), and skips fetching when `/api/v1/me` reports that module as disabled.

## Build planner (L03 T9)

`BuildPlanner.tsx` is the page at `/planning/build` (Production menu, and a link from Planning); `PlannerSettings.tsx` is the **Build planner** category of Settings (facility profile, trade hubs, the hub that values stock, hauling rate; every option has its bubble; the category is hidden when `me.modules.planning` is `false`). Reads: `GET /api/v1/planning/trees` (list, headers only), `…/trees/{tree}` (priced again by the server on every read), `…/open-trips`, `…/settings`; writes send the tree `version` the page saw and the token, and a good answer replaces the tree on screen. `api.ts` refuses a figure that contradicts its state (a complete figure with no total, an unknown one with an amount) instead of showing a guess.

- **Figures.** Each part shows Build and Buy side by side. Complete: `1,200.50 ISK`. Partial: "At least X ISK for the priced part; N units have no price". Unknown: the word *Unknown* (or *No price data*) with the reason in words, never `0` or blank. Hauling says "Hauling not counted" unless counted. Build figures carry "Formula not yet checked in game".
- **Stale.** A stale offer row is grey with a dashed rule and the words "Stale: seen 1 h 30 min ago, past the freshness limit". The *Cheaper to build / buy* chip appears only when the API's `verdict.mark` says so; otherwise a "Not ranked: …" line names the blocking side in words. The page never ranks figures itself.
- **Accept dialog** (`components/Dialog.tsx`: modal, focus moves in and returns, Tab stays inside, Escape closes): shows the quantity, the price it saw (re-read when the dialog opens) with a stale warning, the trip and hold choice, and "What will be created" (the committed suggestion and one return line). Repeating it adds nothing; the server's refusals (`conflict`, `plan_started`, `suggestions_off`, `dispatch_paused`, `rejected`) are shown in fixed words and the dialog stays open. A part you already committed but that is on no trip says so.
- **Settings the tree needs.** `no_facility_profile` and `no_hub` reasons produce a notice with a link to Settings, Build planner.
- **Phones.** Below 48rem the hub table becomes stacked labelled lines.
- Tests: `BuildPlanner.test.tsx`, `PlannerSettings.test.tsx`, `api.planner.test.ts`, `components/Dialog.test.tsx`, `fixtures/planner.ts` (synthetic ids and prices), `e2e/planner.spec.ts` (axe at 1280 and 375, dialog focus, token and body sent). The goal wire form gained `to_build` and the `build` policy; the Planning page shows such lines in words and offers no Wait/Buy for them.
- **Names instead of ids (T9b).** The page reads `GET /api/v1/planning/names` once for every item, hub and stock location it is about to show (it waits for the list and the open tree, keeps the last names while the next tree loads, and sends at most 100 ids per request) and puts them in `NamesContext`. A known name is the main text with its id beside it in small grey text, `Tritanium (ID 34)`; labels and sentences (`aria-label`s, the accept dialog title, the confirmation) use the name alone. An unknown name, a structure, or a failed read falls back to the words the page had before, `Item 34`, `Hub 60003760`, `location 60003760`: never blank, and no error message, because names are decoration. Tree headings and the list show the tree's build location too ("Builds at …").
- **Item and build location boxes** (`components/NameSearch.tsx`). Both are WAI-ARIA comboboxes with a list popup: typing searches `GET /api/v1/planning/names/search` (items or NPC stations); ArrowDown/ArrowUp move, Enter chooses, Escape closes, Tab leaves; the list overlays the form so closing it never moves the controls; a search that fails or finds nothing says so in a status line beside the box. Nothing is chosen until the pilot chooses it. A plain id typed into the box is accepted as that id (an extra option "Use location id N"), because a structure has no catalog name; text that is neither a choice nor an id is refused with "Choose … from the list, or type its id" before anything is sent. The label is a sibling of the list, not its parent, so the list never becomes part of the box's name.
- Tests: `BuildPlanner.test.tsx` (names, fallbacks, the boxes by keyboard and mouse), `api.planner.test.ts` (names and search, batching over 100 ids), `e2e/planner.spec.ts` (axe with the list open, keyboard pick, unreadable names).
- Not covered: screen-reader pass by hand (axe only); choosing a build location from stock; a structure's name (the catalog holds NPC stations only); the in-game orbit name of a station (see the [name amendment of ADR 0046](../adr/0046-build-tree-on-the-planning-module.md#amendment-names-instead-of-ids-t9b-2026-12-31)).

## Profit finder (L04 T9)

`Profit.tsx` (with `ProfitDetail.tsx`, `ProfitSettings.tsx`, `profitParts.tsx`, `profitWords.ts` and `styles/profit.css`) is the page at `/planning/profit` (Production menu, and a link from Planning). It reads `GET /api/v1/planning/profit` (list, with this view's `objective` and `basis` as query parameters), `…/profit/settings` (settings, watchlist, hidden blueprints) and `…/profit/{product}` (detail, read when it is opened). Writes send the token; settings send the version the page saw and a `409` reloads them. `api.ts` refuses a figure that contradicts its state, a group or reason it does not know, and a watched row that can build.

- **Exact figures.** ISK is integer hundredths as text, shown with `BigInt` and the unit (`ISK`, `ISK/h`, `ISK/m³`, `%` from basis points). The only figure the page derives is the listed price's profit per hour (`profit × 3,600 / seconds`, floored with `BigInt`, so a loss is never understated), because the wire carries the listed profit but not its hourly figure. The page never ranks: the server's order is shown, and the column of the chosen objective carries `aria-sort="descending"`.
- **Unknown is a word.** Unknown, partial and stale figures are written as such with their reasons (`REASON_WORDS`), never as `0` or a blank cell. A stale row is grey with a dashed rule and "Stale: prices seen 1 h 30 min ago, past the freshness limit". A partial row says "The market takes 6 of 10 units". A cannot-tell row names each unknown part and may show "Profit before fees", labelled and not ranked.
- **Formula label.** The banner is shown while `formula` is `not_yet_checked`, and each row shows the row's own `label` text (data, not a page string).
- **Watchlist (owner decision D1 b).** A watched row says "Not owned", "Blueprint not owned, cost of getting one not included" and its assumed ME and TE (editable: the same POST again), and never offers "Build this". "Build this" appears only on owned rows and links to `/app/planning/build?product=…&units=…`; the build page reads the two values strictly (`parseBuildPrefill`), fills the form, shows the item's name and creates nothing until the pilot presses Create tree.
- **Borrowed skills (amendment T11).** A watched row also says "Fees and job time borrowed from X's skills" (from `borrowed_from_character_id`; never "X's blueprint"), or "No character with skills to borrow, so fees stay unknown". The settings drawer has a select "Character whose skills price items you do not own" (default option first, saved as `null`).
- **Settings drawer** (`Dialog`, wide): every option has its bubble (ranking, sale price, batch runs, trade hubs, valuation hub, build location, skills for items you do not own, facility profile, minimum margin, cap on ISK invested). Percent and ISK are parsed to basis points and hundredths as text in the browser, with at most two decimals.
- **Seen mark.** Opening the detail sends `POST …/seen` once, after it rendered; a list read writes nothing.
- **Names.** One read of the names of every product, hub and blueprint shown (the same `NamesContext` as the build planner, now in `names.tsx`); the first read is awaited so rows do not flash ids, and a failed read leaves `Item N` with no message.
- **States.** Loading, module off, unavailable, signed out, not configured (no hub), no blueprints read yet, nothing ranked, and a refresh that fails while rows are on screen (they stay, with a notice). Below 48rem the tables become stacked labelled lines.
- Tests: `Profit.test.tsx`, `profitWords.test.ts`, `api.profit.test.ts`, `BuildPlanner.test.tsx` (prefill), `App.test.tsx` (route, menu, prefill), `fixtures/profit.ts` (synthetic), `e2e/profit.spec.ts` (axe at 1280 and 375, keyboard dialog, token and body sent, prefill).
- Not covered: a screen-reader pass by hand (axe only); the page against the real backend (T10).

## Settings rule: categories and information bubbles

Settings are grouped by category, and every option and every action inside them carries an information bubble. This is a rule for every present and future setting, not a one-off.

- A category is an `h2` inside a `section` (`.settings-category`). Today's categories are **Account** (active character, sign out), **EVE access** (permissions: connect, reconnect, disconnect), **Build planner** (L03) and **Notifications** (Discord). A category renders only when it holds at least one real option or status; do not add an empty heading as a placeholder, and add a new category in the same change as its first option.
- The bubble is `components/InfoTip.tsx`: a button named `About <label>` with `aria-expanded` and `aria-controls`, which opens a short `role="note"` text inline, below the option, in the page flow. It is never a hover-only tooltip and never an overlay, so it cannot clip at 375 px or hide from keyboard and touch users. Escape closes it and returns focus to the button. The text says what the option does, what it changes and what it does not touch, in plain words.
- A new option ships with its bubble in the same change. `App.test.tsx` counts the bubbles against the options (for example one `About connecting …` per Connect button), and `e2e/today.spec.ts` opens one at both widths under axe.
- A button that carries a bubble keeps its visible word inside its accessible name (axe `label-content-name-mismatch`), so the bubble is a separate control beside it, not part of its label.

## Today and the module pages

`Today.tsx` reads `GET /api/v1/today` and shows three regions in this order: *Needs you now*, *Blocked goals*, *Worth a look*, each a hairline-separated list of rows (title link into the module, source chip, due time in words, data age, detail, Snooze). There is no "done" button: an item leaves when the next read of EVE data or a recorded action no longer produces it. Snooze hides one item until the facts behind it change; snoozed items sit under a collapsed *Snoozed (n)* list with *Show again*. A source that could not be read is named in an alert instead of silently shrinking the list. `Industry.tsx`, `Colonies.tsx` and `Planning.tsx` are read-first pages; their only writes are recording a delivery (industry) and switching a line between waiting and buying (planning), both with the version the page saw and a reload on `409`. Unknown amounts render as "Unknown", never `0`. `ResultGate` handles loading, module off, unavailable and signed out once for all of them. Tests: `Today.test.tsx`, `ModulePages.test.tsx`, `InfoTip.test.tsx`, `api.l02.test.ts`, `e2e/today.spec.ts` (axe at 1280 and 375).

## State and data

- Every view is a discriminated union of states, as in `App.tsx`: `loading`, `ready`, `empty`, `signed-out`, `unavailable`, plus partial states when one panel fails without hiding the rest. Render each state explicitly; no boolean flag soup.
- `api.ts` validates every response shape at runtime and returns a typed result (`{ kind: "ok" | "signed-out" | "unavailable" … }`); components never parse JSON or read status codes.
- Ignore stale responses: a newer load or a sign-out invalidates earlier requests (the generation counter in `App.tsx`).
- Mutating requests send the `csrf_token` from `/api/v1/me` as documented in the web API. The session cookie is `HttpOnly`; the app never sees or stores it.
- No `localStorage` or `sessionStorage` for workspace data. Server state is re-fetched, not cached across sessions.
- Money arrives as integer hundredths and is formatted for display only; never do ISK arithmetic in floating point. Unknown values stay `null` and render as a word ("Unknown", "Not loaded"), never `0`.
- Show data age for anything that comes from ESI or market collection.

## Styling

- Tokens from DESIGN.md become CSS custom properties in `styles/tokens.css`; components use only those properties. A colour, radius or spacing value outside the tokens is a DESIGN.md change first.
- Plain CSS files with component-scoped class names (`.line-diagram__stop`). No CSS-in-JS runtime.
- Mobile-first media queries; breakpoints 640px and 1024px as in DESIGN.md Layout.
- Fonts: Overpass, Latin-subset WOFF2 files and its OFL licence under `apps/web/src/fonts/` (provenance and rebuild steps in its README), `font-display: swap`, preloaded from `index.html`; Vite hashes the file into `assets/`, which the server caches as immutable. Do not pull it from an npm font package or a CDN.
- Icons: `public/favicon.svg` (source), `favicon.ico` (16/32/48) and `apple-touch-icon.png` (180), linked from `index.html`. The mark is a line with three stops on Graphite Ground in Signal Blue and Signboard White; it is a placeholder like `assets/icon.svg` and uses no CCP imagery. `src/assets.test.ts` checks the links and files.
- Respect `prefers-reduced-motion`: transitions are short and optional; nothing depends on animation to be understood.

## Accessibility (WCAG 2.2 AA)

- Semantic HTML first: `header`, `nav`, `main`, headings in order, `table` for tabular data, `button` for actions and `a` for navigation.
- One `h1` per view; on view change move focus to it (`tabIndex={-1}`), as the shell already does.
- Status messages use `role="status"`; errors that need action use `role="alert"`.
- Every interactive element is keyboard reachable with a visible focus ring; targets at least 44×44 CSS px on touch layouts (24px minimum anywhere).
- State never by colour alone (DESIGN.md Line Identity Rule). The line diagram has a text equivalent: an ordered list of stops with their state.
- No horizontal page scroll at 320px width; text resizes to 200% without loss.

## Copy

Plain, actionable, no internals: say what happened, whether anything changed, and what to do next ("Could not sign out. Check your connection and try again."). Use EVE terms players use (ISK, m³, jumps, hangar, courier contract). Never show IDs, stack traces or status codes.

## Tests

Test-driven, as in `AGENTS.md`. Commands are in [testing](testing.md).

- **Unit (Vitest + Testing Library, jsdom):** every view state, every `api.ts` result kind including malformed responses, formatting of ISK and volumes, stale-response handling. Query by role and accessible name, not by class.
- **Browser (Playwright, built app, desktop 1280 and mobile 375):** sign-in and sign-out flows, keyboard reachability and order (skip link, navigation sheet, Escape), focus ring, no horizontal scroll, focus after navigation, font and favicon loading. The API is answered by the test; the server side is covered by Go tests.
- **Accessibility (`e2e/a11y.spec.ts`):** `@axe-core/playwright` (dev only, pinned; MPL-2.0, replaces manual contrast checks for the automatable rules) scans every view state with the WCAG 2.0/2.1/2.2 A and AA rule tags at both widths, including the open navigation sheet. A new view adds a scan for each of its states. Axe does not replace a screen-reader pass; record what was and was not checked by hand in the change.
- Live tests against EVE SSO or Discord are opt-in and never run in CI.

## Definition of done for a frontend change

Typecheck, unit tests, build and browser tests pass; every new view has loading, empty, error and signed-out states; keyboard and 320px checks done; DESIGN.md followed or updated in the same change; this document updated when a rule changes.
