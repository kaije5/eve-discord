import { expect, type Page } from "@playwright/test";

export const me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [
    { id: "1", name: "Main Pilot With A Very Long Character Name Indeed", primary: true },
    { id: "2", name: "Alt Pilot", primary: false },
  ],
  discord_connected: true,
  csrf_token: "c".repeat(64),
};

export const details = {
  consent_at_unix_ms: "1765000000000",
  delivery: "needs_attention",
  delivery_reason: "blocked",
  active_alerts: 12,
};

export const grants = {
  offers: [{ id: "assets", scopes: ["esi-assets.read_assets.v1"] }],
  grants: [
    {
      id: "0123456789abcdef0123456789abcdef",
      character_id: "1",
      scopes: ["esi-assets.read_assets.v1", "esi-wallet.read_character_wallet.v1"],
      features: ["assets"],
      status: "active",
      sources: [
        { source: "assets", last_complete_at_unix_ms: "1765000000000", next_eligible_at_unix_ms: null, state: "stale" },
      ],
    },
  ],
};

export const stock = {
  lines: [
    {
      source: "character",
      character_id: "1",
      location_id: "60003760",
      location_class: "station",
      location_label: "Jita IV - Moon 4",
      has_alias: false,
      type_id: 34,
      type_name: "Tritanium",
      eligible: 1500,
      assembled: 0,
      fitted: 0,
      hold: 20,
      non_transferable: 0,
      unresolved: 0,
      reserved: 2000,
      available: 0,
      deficit: 500,
      floor: 0,
      eligible_change: -300,
      eligible_volume_micro_m3: "15000",
    },
    {
      source: "character",
      character_id: "1",
      location_id: "1030000000001",
      location_class: "missing",
      location_label: null,
      has_alias: false,
      type_id: 35,
      type_name: "A Very Long Item Name That Keeps Going Past Any Reasonable Column Width",
      eligible: 0,
      assembled: 0,
      fitted: 0,
      hold: 0,
      non_transferable: 0,
      unresolved: 40,
      reserved: 0,
      available: 0,
      deficit: 0,
      floor: 0,
      eligible_change: null,
      eligible_volume_micro_m3: null,
    },
  ],
  snapshots: [
    { character_id: "1", committed_at_unix_ms: "1765000000000", observed_at_unix_ms: "1765000000000", skipped_invalid: 2 },
  ],
  manual: [
    {
      id: "b".repeat(32),
      location_id: "60003760",
      location_label: "Jita IV - Moon 4",
      type_id: 34,
      type_name: "Tritanium",
      quantity: 5,
      author: "Main Pilot With A Very Long Character Name Indeed",
      updated_at_unix_ms: "1765000000000",
      version: 1,
    },
  ],
  floors: [{ type_id: 34, type_name: "Tritanium", quantity: 100 }],
  reservations_enabled: true,
};

export const obligations = {
  obligations: [
    {
      id: "a".repeat(32),
      origin: "esi",
      kind: "item_exchange",
      role: "acceptor",
      phase: "in_progress",
      title: "Tritanium swap with a rather long contract title that has to wrap",
      character_id: "1",
      contract_id: "42",
      start: { id: "60003760", label: "Jita IV - Moon 4" },
      end: null,
      isk_in: "0",
      isk_out: "123456789",
      collateral: "0",
      volume_micro_m3: null,
      deadline_at_unix_ms: "1766000000000",
      items_state: "known",
      items: [{ type_id: 34, type_name: "Tritanium", quantity: 100, side: "receive", kind: "stack" }],
      appraisal: {
        lines: [
          { type_id: 34, type_name: "Tritanium", quantity: 100, side: "receive", basis: "bid", status: "partial", priced_quantity: 30, value: "12000", ladder_cut: false, observed_at_unix_ms: "1765000000000" },
        ],
        receive_liquidation: "12000",
        give_replacement: "0",
        isk_in: "0",
        isk_out: "123456789",
        complete: false,
        net_estimate: null,
      },
      appraisal_note: null,
      stock: [],
      evidence_conflict: true,
      vanished: false,
      reconciliation: "not_required",
      version: 3,
    },
    {
      id: "b".repeat(32),
      origin: "manual",
      kind: "courier",
      role: null,
      phase: "settled",
      title: "hand-off",
      character_id: null,
      contract_id: null,
      start: { id: "60003760", label: "Jita IV - Moon 4" },
      end: null,
      isk_in: "100000050",
      isk_out: "0",
      collateral: "5000000000",
      volume_micro_m3: "5000500000",
      deadline_at_unix_ms: null,
      items_state: "sealed",
      items: [],
      appraisal: null,
      appraisal_note: "sealed",
      stock: [],
      evidence_conflict: false,
      vanished: false,
      reconciliation: "needs_review",
      version: 2,
    },
  ],
  sources: [{ character_id: "1", committed_at_unix_ms: "1765000000000", observed_at_unix_ms: "1765000000000", skipped_invalid: 1, skipped_other: 2 }],
  imports_enabled: true,
  reminders_enabled: false,
  committed_volume_micro_m3: "5000500000",
};

export const finance = {
  sales: [
    {
      id: "a".repeat(32),
      origin: "wallet",
      type_id: 34,
      quantity: "40",
      unit_price: "800",
      gross: "32000",
      fees: "1000",
      basis: "20000",
      unknown_quantity: "0",
      status: "realized",
      reason: null,
      profit: "11000",
      category: "gas",
      character_id: "1",
      sold_at_unix_ms: "1765000000000",
      version: 3,
    },
    {
      id: "b".repeat(32),
      origin: "manual",
      type_id: 35,
      quantity: "100",
      unit_price: "1000",
      gross: "100000",
      fees: null,
      basis: "0",
      unknown_quantity: "100",
      status: "unresolved",
      reason: "fees_unreconciled",
      profit: null,
      category: "unclassified",
      character_id: "1",
      sold_at_unix_ms: "1765000000000",
      version: 1,
    },
  ],
  lots: [
    {
      id: "d".repeat(32),
      origin: "manual",
      type_id: 34,
      quantity: "100",
      remaining: "60",
      unit_cost: "500",
      fees: "100",
      category: "trading",
      character_id: "1",
      acquired_at_unix_ms: "1764000000000",
      version: 2,
    },
  ],
  transfers: [
    {
      id: "e".repeat(32),
      kind: "isk",
      from_character: "1",
      to_character: "2",
      type_id: null,
      quantity: null,
      amount: "50000000",
      moved_at_unix_ms: "1765000000000",
    },
  ],
  sources: [
    {
      character_id: "1",
      committed_at_unix_ms: "1765000000000",
      observed_at_unix_ms: "1765000000000",
      skipped_invalid: 1,
      skipped_other: 2,
    },
  ],
  realized_total: "11000",
  unresolved_gross: "100000",
  unresolved_sales: 1,
  unsold_cost: "30000",
  unsold_cost_unknown_quantity: "5",
  imports_enabled: true,
};

export async function api(
  page: Page,
  status: number,
  body?: unknown,
  grantsBody?: unknown,
  stockBody?: unknown,
  obligationsBody?: unknown,
  financeBody?: unknown,
) {
  await page.route("**/api/v1/finance", (route) =>
    financeBody === undefined
      ? route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(financeBody) }),
  );
  await page.route("**/api/v1/obligations", (route) =>
    obligationsBody === undefined
      ? route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(obligationsBody) }),
  );
  await page.route("**/api/v1/stock", (route) =>
    stockBody === undefined
      ? route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(stockBody) }),
  );
  await page.route("**/api/v1/grants", (route) =>
    grantsBody === undefined
      ? route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(grantsBody) }),
  );
  await page.route("**/api/v1/dashboard", (route) =>
    route.fulfill({
      status: status === 200 ? 200 : status,
      contentType: "application/json",
      body: JSON.stringify({ discord: details }),
    }),
  );
  await page.route("**/api/v1/me", (route) =>
    route.fulfill({ status, contentType: "application/json", body: body ? JSON.stringify(body) : "" }),
  );
}

export async function noHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  expect(overflow).toBeLessThanOrEqual(0);
}

export const TRIP_ID = "a".repeat(32);
const HOLD_ID = "b".repeat(32);

export const tripList = {
  trips: [
    {
      id: TRIP_ID,
      name: "Jita run with a long name that has to wrap on a narrow screen",
      version: 7,
      phase: "in_transit",
      custody_open: true,
      updated_at_unix_ms: "1765000000000",
      to_collect: 0,
      in_custody: 50,
    },
  ],
};

export const tripDetail = {
  id: TRIP_ID,
  name: "Jita run with a long name that has to wrap on a narrow screen",
  version: 7,
  phase: "in_transit",
  custody_open: true,
  origin: "Jita",
  destination: "Home",
  outbound: { gate_jumps: 8, wormhole_crossings: 1 },
  inbound: { gate_jumps: 8, wormhole_crossings: 1 },
  exit: { label: "J123456", kind: "wormhole", reported_at_unix_ms: "1765000000000", state: "stale" },
  holds: [
    {
      id: HOLD_ID,
      name: "Cargo",
      capacity_micro_m3: "100000000",
      accepted: null,
      used_outbound_micro_m3: "500000",
      used_return_micro_m3: "300000",
    },
  ],
  lines: [
    {
      id: "c".repeat(32),
      leg: "outbound",
      type_id: 34,
      type_name: "Tritanium",
      quantity: 50,
      hold_id: HOLD_ID,
      loaded_volume_micro_m3: "500000",
      source: { kind: "manual", character_id: null, location_id: "60003760" },
      requirement_ref: "manual",
      value_limit_hundredths: null,
      allocated: true,
      collected: 50,
      delivered: 0,
      returned: 0,
      lost: 0,
      in_custody: 50,
    },
    {
      id: "d".repeat(32),
      leg: "return",
      type_id: 34,
      type_name: "Tritanium",
      quantity: 30,
      hold_id: HOLD_ID,
      loaded_volume_micro_m3: "300000",
      source: null,
      requirement_ref: "build A",
      value_limit_hundredths: null,
      allocated: false,
      collected: 0,
      delivered: 0,
      returned: 0,
      lost: 0,
      in_custody: 0,
    },
  ],
  history: [
    { at_unix_ms: "1765000000000", kind: "collected", type_id: 34, quantity: 50, total_after: 50, channel: "discord" },
  ],
  dispatch_enabled: true,
};

/** Answers the trip routes; without a list the server behaves as if logistics were off. */
export async function tripsApi(page: Page, list?: unknown, detail?: unknown) {
  await page.route("**/api/v1/trips", (route) =>
    list === undefined
      ? route.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(list) }),
  );
  if (detail !== undefined) {
    await page.route(`**/api/v1/trips/${TRIP_ID}`, (route) =>
      route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(detail) }),
    );
  }
}

const HOUR_MS = 3_600_000;
const T0 = Date.now();

export const todayBody = {
  items: [
    {
      key: "colonies:extractor:1:2:3",
      source: "colonies",
      band: "needs_now",
      due_unix_ms: String(T0 + 2 * HOUR_MS),
      title: "An extractor on a barren planet stops soon",
      detail: "Restart its program in game.",
      link: "/app/colonies",
      observed_at_unix_ms: String(T0 - HOUR_MS),
    },
    {
      key: "planning:g1:1:missed",
      source: "planning",
      band: "blocked",
      due_unix_ms: null,
      title: "Two Hulks is waiting on a missed pickup",
      detail: null,
      link: "/app/planning",
      observed_at_unix_ms: null,
    },
    {
      key: "grants:sync:x:assets",
      source: "grants",
      band: "worth_a_look",
      due_unix_ms: null,
      title: "The assets data is out of date",
      detail: null,
      link: "/app/settings",
      observed_at_unix_ms: String(T0 - 5 * HOUR_MS),
    },
  ],
  snoozed: [],
  sources: [
    { module: "colonies", state: "ok" },
    { module: "planning", state: "ok" },
    { module: "grants", state: "ok" },
  ],
};

export const industryBody = {
  plans_enabled: true,
  blueprints: [],
  plans: [
    {
      id: "p1",
      name: "Hulks for the fleet",
      blueprint_id: "b1",
      product_type_id: 22544,
      runs: "2",
      status: "finished",
      ends_at_unix_ms: String(T0 - HOUR_MS),
      install_fee: null,
      expected_output: "2",
      delivered_output: null,
      inputs: [],
      version: 3,
    },
  ],
};

export const coloniesBody = {
  colonies: [
    {
      character_id: "1",
      planet_id: "40000001",
      planet_type: "barren",
      last_update_unix_ms: String(T0 - 2 * HOUR_MS),
      observed_at_unix_ms: String(T0 - HOUR_MS),
      pins: [{ pin_id: "9", type_id: 3060, expiry_unix_ms: String(T0 + 2 * HOUR_MS) }],
      flags: [{ kind: "unrouted_extractor" }],
      expected: [{ pin_id: "9", type_id: 2268, kind: "extraction", amount: null, basis: "unknown", until_unix_ms: null }],
    },
  ],
  pickups: [],
};

export const planningBody = {
  suggestions_enabled: true,
  goals: [
    {
      id: "g1",
      name: "Two Hulks",
      product_type_id: 22544,
      units: "2",
      state: "active",
      version: 4,
      plan_id: null,
      inputs_consumed: false,
      delivered_output: null,
      surplus_exportable: "0",
      exported: "0",
      lines: [
        { line_no: 1, revision: 2, type_id: 2268, quantity: "500", policy: "wait", received: "0", needed_now: "500", expected_locally: "0", still_to_buy: "500", to_build: "0", blocked: true },
      ],
      suggestions: [],
      exceptions: [{ line_no: 1, kind: "missed_pickup" }],
    },
  ],
};

/** Answers the Today and module-page endpoints; call after `api`. */
export async function productionApi(page: Page, today: unknown = todayBody) {
  const json = (body: unknown) => ({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  await page.route("**/api/v1/today", (route) => route.fulfill(json(today)));
  await page.route("**/api/v1/industry", (route) => route.fulfill(json(industryBody)));
  await page.route("**/api/v1/colonies", (route) => route.fulfill(json(coloniesBody)));
  await page.route("**/api/v1/planning", (route) => route.fulfill(json(planningBody)));
}
