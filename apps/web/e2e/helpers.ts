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

export async function api(
  page: Page,
  status: number,
  body?: unknown,
  grantsBody?: unknown,
  stockBody?: unknown,
) {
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
