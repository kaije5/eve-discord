import { expect, test, type Page } from "@playwright/test";

const me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [
    { id: "1", name: "Main Pilot With A Very Long Character Name Indeed", primary: true },
    { id: "2", name: "Alt Pilot", primary: false },
  ],
  discord_connected: true,
  csrf_token: "c".repeat(64),
};

const details = {
  consent_at_unix_ms: "1765000000000",
  delivery: "needs_attention",
  delivery_reason: "blocked",
  active_alerts: 12,
};

const grants = {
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

async function api(page: Page, status: number, body?: unknown, grantsBody?: unknown) {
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

async function noHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  expect(overflow).toBeLessThanOrEqual(0);
}

test("signed out: sign-in link, keyboard reachable, fits the screen", async ({ page }) => {
  await api(page, 401, { error: "unauthenticated" });
  await page.goto("/app/");
  const signIn = page.getByRole("link", { name: "Sign in with EVE Online" });
  await expect(signIn).toHaveAttribute("href", "/api/v1/session/login?return=%2Fapp%2F");
  await noHorizontalScroll(page);
  // Focus starts on the page heading, so the next Tab stop is the sign-in link and the skip link
  // is one step back.
  await expect(page.getByRole("heading", { name: "Welcome to EVE Companion" })).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(signIn).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(page.getByRole("link", { name: "Skip to content" })).toBeFocused();
});

test("signed in: characters, Discord state, long names stay inside the screen", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  await expect(page.getByRole("heading", { name: "Your workspace" })).toBeVisible();
  await expect(page.locator("ul.characters li")).toHaveCount(2);
  await expect(page.getByText("Discord is connected.")).toBeVisible();
  await expect(page.getByText("Notifications are on since 2025-12-06.")).toBeVisible();
  await expect(page.getByText(/you blocked the app or closed direct messages/)).toBeVisible();
  await expect(page.getByText("Active alerts: 12")).toBeVisible();
  await noHorizontalScroll(page);
});

test("signing out with the keyboard returns to the signed-out page", async ({ page }) => {
  await api(page, 200, me);
  let token: string | undefined;
  await page.route("**/api/v1/session/logout", (route) => {
    token = route.request().headers()["x-csrf-token"];
    return route.fulfill({ status: 204 });
  });
  await page.goto("/app/");
  const button = page.getByRole("button", { name: "Sign out" });
  await button.focus();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("link", { name: "Sign in with EVE Online" })).toBeVisible();
  await expect(page.getByRole("status")).toHaveText("You are signed out.");
  expect(token).toBe(me.csrf_token);
  // Focus moved to the new page heading instead of vanishing with the button.
  await expect(page.getByRole("heading", { name: "Welcome to EVE Companion" })).toBeFocused();
});

test("an ended session is explained and offers sign-in again", async ({ page }) => {
  await api(page, 200, me);
  await page.route("**/api/v1/session/logout", (route) => route.fulfill({ status: 401 }));
  await page.goto("/app/");
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByRole("alert")).toContainText("Your session ended");
  await expect(page.getByRole("link", { name: "Sign in with EVE Online" })).toBeVisible();
});

test("an unavailable service shows a retry that recovers", async ({ page }) => {
  let calls = 0;
  await page.route("**/api/v1/dashboard", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: '{"discord":null}' }),
  );
  await page.route("**/api/v1/me", (route) =>
    ++calls === 1
      ? route.fulfill({ status: 503, contentType: "application/json", body: '{"error":"unavailable"}' })
      : route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(me) }),
  );
  await page.goto("/app/");
  await expect(page.getByRole("alert")).toContainText("temporarily unavailable");
  await noHorizontalScroll(page);
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(page.getByRole("heading", { name: "Your workspace" })).toBeVisible();
});

test("reloading a direct path inside the app shows the shell, not an error", async ({ page }) => {
  await page.goto("/app/some/deep/path");
  await expect(page.getByRole("heading", { name: "Page not found" })).toBeVisible();
  await page.reload();
  await expect(page.getByRole("heading", { name: "Page not found" })).toBeVisible();
  await page.getByRole("link", { name: "Back to start" }).click();
  await expect(page).toHaveURL(/\/app\/$/);
});

test("the page loads no external resources and raises no console errors", async ({ page }) => {
  const external: string[] = [];
  const errors: string[] = [];
  page.on("request", (r) => {
    if (!r.url().startsWith("http://127.0.0.1:4173/")) external.push(r.url());
  });
  // The browser logs the expected 401 of a signed-out visit; anything else is a real error.
  page.on(
    "console",
    (m) => m.type() === "error" && !m.text().includes("status of 401") && errors.push(m.text()),
  );
  await api(page, 401);
  await page.goto("/app/");
  await expect(page.getByRole("link", { name: "Sign in with EVE Online" })).toBeVisible();
  expect(external).toEqual([]);
  expect(errors).toEqual([]);
});

for (const size of [
  { name: "1280", width: 1280, height: 800 },
  { name: "375", width: 375, height: 700 },
]) {
  test(`grants panel is keyboard reachable at ${size.name}`, async ({ page }) => {
    await page.setViewportSize({ width: size.width, height: size.height });
    await api(page, 200, me, grants);
    let deleted: string | undefined;
    await page.route("**/api/v1/grants/*", (route) => {
      deleted = route.request().headers()["x-csrf-token"];
      return route.fulfill({ status: 204 });
    });
    await page.goto("/app/");
    const panel = page.getByRole("region", { name: "EVE permissions" });
    await expect(panel).toBeVisible();
    await expect(panel).toContainText("esi-wallet.read_character_wallet.v1");
    await expect(panel).toContainText("out of date, last complete 2025-12-06");
    await noHorizontalScroll(page);
    // Keyboard only: reach Disconnect, confirm with Enter.
    const disconnect = panel.getByRole("button", { name: /^Disconnect Main Pilot/ });
    await disconnect.focus();
    await expect(disconnect).toBeFocused();
    await page.keyboard.press("Enter");
    const confirm = panel.getByRole("button", { name: "Yes, disconnect" });
    await expect(confirm).toBeVisible();
    await noHorizontalScroll(page);
    await confirm.focus();
    await page.keyboard.press("Enter");
    await expect(panel.getByText("No permissions have been granted.")).toBeVisible();
    expect(deleted).toBe(me.csrf_token);
  });
}

test("the permissions panel is absent when the server has grants off", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  await expect(page.getByRole("heading", { name: "Your workspace" })).toBeVisible();
  await expect(page.getByRole("region", { name: "EVE permissions" })).toHaveCount(0);
});
