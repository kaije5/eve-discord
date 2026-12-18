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

export async function api(page: Page, status: number, body?: unknown) {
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
