# Frontend

Authoritative source for how the web app in `apps/web` is built: structure, state, data access, styling, accessibility and tests. Visual rules (colours, type, layout, the line diagram) are in [DESIGN.md](../../DESIGN.md); product context is in [PRODUCT.md](../../PRODUCT.md); the HTTP contract is in [web API](../integrations/web-api.md). Decisions: [ADR 0027](../adr/0027-companion-web-and-discord.md), [ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md).

## Stack and boundaries

- React 19 + TypeScript (strict), built by Vite into `apps/web/dist`. pnpm, version pinned in `package.json` (`packageManager`), lockfile committed, `pnpm install --frozen-lockfile` everywhere.
- Build-only Node. The Rust app (`apps/companion/src/web_assets.rs`) serves the built files under `/app/`; there is no Node server, no SSR and no second runtime.
- The app talks only to its own origin: `/api/v1/*` and `/auth/*`. No third-party scripts, fonts, analytics or CDNs.
- New runtime dependencies need a reason recorded in the change (what it replaces, bundle cost, licence). Prefer the platform and React over a library. No UI kit or CSS framework: components follow DESIGN.md.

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

This is the target layout. The P01 shell is still flat (`App.tsx`, `api.ts`, `styles.css`); move to it when the first new view lands, not as a separate refactor.

- A feature folder mirrors a backend module. Features may import `components/` and `api.ts`, never another feature, matching the module rule in `AGENTS.md`.
- Components are function components with typed props. No class components, no default exports.
- Routing stays path-based under `/app/` with `history.pushState` until navigation needs more; adding a router library needs a reason recorded in the change.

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
- Fonts: Overpass, Latin-subset WOFF2 files and its OFL licence under `apps/web`, `font-display: swap`, preloaded from `index.html`. Do not pull it from an npm font package or a CDN.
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
- **Browser (Playwright, built app, desktop 1280 and mobile 375):** sign-in and sign-out flows, keyboard reachability, no horizontal scroll, focus after navigation. The API is answered by the test; the server side is covered by Rust tests.
- Live tests against EVE SSO or Discord are opt-in and never run in CI.

## Definition of done for a frontend change

Typecheck, unit tests, build and browser tests pass; every new view has loading, empty, error and signed-out states; keyboard and 320px checks done; DESIGN.md followed or updated in the same change; this document updated when a rule changes.
