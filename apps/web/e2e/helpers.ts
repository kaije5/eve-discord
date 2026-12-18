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

export async function api(page: Page, status: number, body?: unknown, grantsBody?: unknown) {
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
