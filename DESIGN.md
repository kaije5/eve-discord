---
name: EVE Companion
description: A private EVE Online logistics workspace where trips and supply chains read like transit lines.
colors:
  signal-blue: "#5b9bf0"
  line-green: "#2fa35a"
  line-red: "#f0604d"
  line-yellow: "#f2c230"
  graphite-ground: "#121417"
  platform-panel: "#1d2126"
  signboard-white: "#f1f1ee"
  timetable-grey: "#9aa0a6"
  control-edge: "#737b85"
  hairline: "#2c3238"
typography:
  headline-welcome:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "2rem"
    fontWeight: 600
    lineHeight: 1.25
  headline:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "1.5rem"
    fontWeight: 600
    lineHeight: 1.25
  title:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "1.125rem"
    fontWeight: 600
    lineHeight: 1.35
  body:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "1rem"
    fontWeight: 400
    lineHeight: 1.5
  label:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "0.8125rem"
    fontWeight: 500
    lineHeight: 1.35
    letterSpacing: "0.04em"
  figure:
    fontFamily: "Overpass, system-ui, sans-serif"
    fontSize: "1rem"
    fontWeight: 400
    lineHeight: 1.5
    fontFeature: "\"tnum\" 1, \"zero\" 1"
rounded:
  control: "4px"
  icon: "2px"
  pill: "999px"
spacing:
  "1": "4px"
  "2": "8px"
  "3": "12px"
  "4": "16px"
  "6": "24px"
  "8": "32px"
  "12": "48px"
components:
  button-primary:
    backgroundColor: "{colors.signal-blue}"
    textColor: "{colors.graphite-ground}"
    rounded: "{rounded.control}"
    height: "44px"
    padding: "0 16px"
  button-secondary:
    backgroundColor: "{colors.platform-panel}"
    textColor: "{colors.signboard-white}"
    rounded: "{rounded.control}"
    height: "44px"
    padding: "0 16px"
  table-row:
    height: "36px"
  table-row-touch:
    height: "44px"
  topbar:
    backgroundColor: "{colors.platform-panel}"
    height: "60px"
---

<!-- SEED: established with the user before implementation; re-run /impeccable document once there's code to capture the actual tokens and components. -->

# Design System: EVE Companion

Visual authority for the web app in `apps/web`. Product truth lives in [PRODUCT.md](PRODUCT.md); build rules (React structure, state, testing) live in [docs/development/frontend.md](docs/development/frontend.md). The direction "Transit Line" was chosen on 2026-12-18. It is implemented in `apps/web/src/styles/` (tokens in `tokens.css`) and `apps/web/src/components/`; where code and this file disagree, this file wins and the code is fixed.

## Overview

**Creative North Star: "The Line Diagram"**

A pilot reads their plan the way a rider reads the line diagram above a train door: one line, ordered stops, what happens at each stop, and where they are now. Trips (home → Jita → home), supply chains (planet → factory → market) and obligations (courier pickup → delivery) are drawn as lines with stops. Everything else on the screen is a calm, dense working product: standard navigation, standard controls, tables with tabular figures.

The surface is dark because the scene is dark: the pilot sits beside the EVE client, often at night, often on a second monitor, glancing across. A graphite ground keeps the browser from flaring next to the game. Colour is not decoration; it identifies lines and signals service state, like a transit network's line colours and disruption notices.

Density is high but legible: tables before cards, figures aligned, every number with its unit. Stale, missing or uncertain data is drawn honestly (a broken line, a word), never hidden and never shown as zero.

**Key Characteristics:**
- Graphite ground, flat tonal panels, 1px hairlines; no shadows.
- Four line colours identify routes; status always carries a word.
- Neo-grotesque signage type, tabular figures everywhere numbers align.
- The line diagram is the one signature element; the rest is a clean standard web app.
- Planned is dashed, done is filled, pending is hollow, stale is broken.

## Colors

Restrained graphite neutrals carrying four saturated transit line colours. Values below were fixed in the direction round and checked for contrast (ratios against Graphite Ground / Platform Panel).

### Primary
- **Signal Blue** (#5b9bf0): the interactive colour: links, primary buttons (Graphite Ground text on it, 6.5:1), focus rings, the current-position marker, and the first route line. 6.5:1 on ground, 5.7:1 on panel.

### Secondary (line colours)
- **Line Green** (#2fa35a): second route line; "good service" status (with a word). 5.7:1 / 5.0:1.
- **Line Red** (#f0604d): third route line; "disrupted / needs attention" status (with a word). 5.7:1 / 5.0:1.
- **Line Yellow** (#f2c230): fourth route line; "caution / delayed / stale" status (with a word). 11:1 / 9.7:1.

### Neutral
- **Graphite Ground** (#121417): page background.
- **Platform Panel** (#1d2126): raised regions: nav rail, table headers, popovers, selected rows.
- **Signboard White** (#f1f1ee): primary text and stop dots' fill. 16.3:1 / 14.3:1.
- **Timetable Grey** (#9aa0a6): secondary text, units, captions. 7.0:1 / 6.1:1.
- **Control Edge** (#737b85): borders of inputs, buttons and other controls (meets the 3:1 non-text rule: 4.3:1 / 3.8:1).
- **Hairline** (#2c3238): dividers and table rules only; never the sole boundary of a control.

### Named Rules
**The Line Identity Rule.** A route colour identifies one route within a view and is drawn as a line or a round line bullet. In the view where Line Red is a route, disruption is still spelled out in words; colour is never the only carrier of state.

**The Four Lines Rule.** At most four route colours in one view. A fifth route reuses a colour only in a separate view, never side by side.

**The Text-Safe Rule.** Use only the values above for text. Do not darken or tint them for text on Platform Panel; all pass 4.5:1 as listed.

## Typography

**Display Font:** Overpass (variable, weights 400–600 used; fallback `system-ui, sans-serif`)
**Body Font:** Overpass
**Label/Mono Font:** none; figures use Overpass tabular numerals with slashed zero (`font-feature-settings: "tnum" 1, "zero" 1`)

**Character:** Transit signage. Overpass is an open-source (OFL) family based on Highway Gothic, the US road-sign face: upright, plain, legible at small sizes. No italics for emphasis. One family carries the whole app. Chosen 2026-12-18; source: the OFL files in the `google/fonts` repository, self-hosted as Latin-subset WOFF2 under `apps/web` with its licence file.

### Hierarchy
Standard density, about a 1.25 ratio:

- **Headline, welcome** (600, 2rem / 32px, 1.25): only the signed-out welcome view.
- **Headline** (600, 1.5rem / 24px, 1.25): one per view, the view's name ("Your workspace", "Trip to Jita").
- **Title** (600, 1.125rem / 18px, 1.35): section headings within a view.
- **Body** (400, 1rem / 16px, 1.5): prose and table cells. Prose max 70ch.
- **Label** (500, 0.8125rem / 13px, uppercase, +0.04em): stop names on the line diagram, table column headers, line bullet letters.
- **Figure** (body size, tabular with slashed zero, right-aligned in tables): ISK, m³, quantities, jumps, times.

Nothing smaller than 13px.

### Named Rules
**The Aligned Figures Rule.** Every number that sits in a column uses tabular figures and right alignment, and carries its unit (ISK, m³, j, h).

**The Self-Hosted Rule.** Font files ship with the app under `apps/web`; no third-party font CDN (privacy and the app's content security policy).

## Layout

Standard Operate shell; the world never supplies the layout.

- **Desktop (≥ 768px):** sticky top menubar on Platform Panel (`60px` min-height, 1px Hairline bottom rule) with the product brand, menus containing dropdown submenus (`Logistics` → `Stock`, `Obligations`, `Trips`), a `Settings` link, and an active character indicator on the right. Content is full width up to 80rem (1280px) with a 24px gutter; prose blocks cap at 70ch.
- **Phone (< 768px):** top bar with the product brand and a `Menu` button; navigation opens as a drawer listing the same grouped submenus and `Settings`. No horizontal page scroll down to 320px.
- **Line diagram:** horizontal across the content width on desktop; vertical (stops stacked top to bottom, line on the left) below 640px. On a phone one trip leg is shown at a time.
- **Tables:** on narrow screens, low-priority columns drop first; a row never scrolls horizontally inside the page unless it is a wide data table with a visible scroll affordance.
- **Rhythm:** 4px grid, steps 4 · 8 · 12 · 16 · 24 · 32 · 48px. More space above a heading than below it (32px above a title, 12px below). Gutters 16px on phones, 24px from 640px.
- **Density:** standard. Table rows 36px on desktop, 44px on touch layouts; buttons and inputs 44px high.

## Elevation & Depth

Flat. Depth comes from tone only: Graphite Ground for the page, Platform Panel for raised regions, Hairline rules between rows. No drop shadows, no glass, no gradients. Overlays (menus, dialogs) sit on Platform Panel with a Control Edge border and a dimmed backdrop.

### Named Rules
**The Flat Network Rule.** A transit diagram has no shadows; neither does this app.

## Shapes

- **Line diagram geometry:** line 4px thick; stops 12px in diameter, interchanges 16px; planned segments dashed 4px on, 4px off; stops at least 96px apart horizontally (48px vertically in the stacked phone layout).
- **Stops:** circles. Filled Signboard White = done; hollow with a line-coloured ring = pending; double ring (white ring, ground centre) = interchange, where several routes or characters meet.
- **Lines:** solid = committed; dashed = planned, not yet committed; a gap with a short break marker and a "Stale" or "Unknown" label = data that is out of date or missing; struck through with "Cancelled" = cancelled.
- **Line bullets:** round badges in a route colour holding one or two label characters (route or trip identifier).
- **Controls:** 4px-radius rectangles, like signboards. Pills only for line bullets and status chips.
- **Portraits and item icons:** character portraits from `images.evetech.net` (allowed once the CSP change in [frontend](docs/development/frontend.md#content-security-policy) lands) are circular, like stops; item type icons are square with 2px radius.

## Do's and Don'ts

### Do:
- **Do** draw every trip, supply chain and courier obligation with the line diagram when sequence matters; use a table when it does not.
- **Do** spell out state in words ("Delivered", "Planned", "Stale since 14:20", "Needs attention") next to any colour or line form.
- **Do** show data age where data comes from ESI or market collection, and draw stale data as a broken line, not as missing.
- **Do** keep ISK exact and formatted with thousands separators; never round silently.
- **Do** use standard web controls: buttons, links, inputs, selects, tabs, tables with sortable headers.
- **Do** keep the visible focus ring (3px Signal Blue, 2px offset) on every interactive element.
- **Do** label synthetic demonstration data as synthetic.
- **Do** group settings by category, and give every option and action in them an information bubble: a 44px icon button named "About …" that opens a short note inline, in the page flow, never as a hover tooltip or overlay. A category appears only when it holds a real option. See [frontend](docs/development/frontend.md#settings-rule-categories-and-information-bubbles).
- **Do** list work to do as hairline-separated rows under a heading in words (Today's bands), not as cards.

### Don't:
- **Don't** use CCP logos, EVE game art or the in-game UI's look as branding; the app must not appear official.
- **Don't** imitate a game HUD, a terminal or a cockpit; the world lends colour, type, density and the line diagram only.
- **Don't** use shadows, glassmorphism, gradients or glowing edges.
- **Don't** use a route colour as the only signal of state, or more than four route colours in one view.
- **Don't** show unknown or failed values as zero or as an empty cell without a word.
- **Don't** load fonts or scripts from third-party hosts.
