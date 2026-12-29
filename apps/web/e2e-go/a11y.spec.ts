import { expect, test } from "@playwright/test";
import { call, expectNoAxeViolations, goTo, newBrowser, noHorizontalScroll, pilotId, seed, signIn } from "./support";

test("Settings: grouped by category, every option has an information bubble that opens inline and closes with Escape", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  await signIn(page, request, "full", pilotId(info, 71), "Alpha Access");
  await goTo(page, info, "Settings");
  await expect(page.getByRole("heading", { level: 1, name: "Settings" })).toBeFocused();
  for (const name of ["Account", "EVE access", "Notifications"]) {
    await expect(page.getByRole("heading", { level: 2, name })).toBeVisible();
  }
  // Each Connect button has its own bubble; the bubbles open in the page flow, never as an overlay.
  const connects = await page.getByRole("button", { name: /^Connect .* for Alpha Access$/ }).count();
  expect(connects).toBeGreaterThan(0);
  expect(await page.getByRole("button", { name: /^About connecting .* for Alpha Access$/ }).count()).toBe(connects);
  const bubble = page.getByRole("button", { name: "About signing out" });
  await bubble.click();
  await expect(page.getByRole("note")).toContainText("Ends this session");
  await expect(bubble).toHaveAttribute("aria-expanded", "true");
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);
  await page.keyboard.press("Escape");
  await expect(page.getByRole("note")).toHaveCount(0);
  await expect(bubble).toBeFocused();
  await context.close();
});

test("every page of the shell passes axe and fits the screen with real data behind it", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 72);
  const m = await signIn(page, request, "full", char, "Alpha Pages");
  const ok = async (r: Promise<{ status: number; text: string }>) => {
    const got = await r;
    expect(got.status, got.text).toBe(200);
  };
  await ok(call(page, m.csrf_token, "POST", "/api/v1/stock/manual", { location_id: "60003760", type_id: 34, quantity: 1000 }));
  await seed(request, "full", "colony", m.workspace.id, char);
  await seed(request, "full", "industry-finished", m.workspace.id, char);
  const trip = await call(page, m.csrf_token, "POST", "/api/v1/trips", { name: "Jita run", origin: "Jita", destination: "Home" });
  expect(trip.status, trip.text).toBe(200);
  await ok(call(page, m.csrf_token, "POST", "/api/v1/obligations/manual", {
    kind: "item_exchange", title: "Ship the hulls", start_location_id: "60003760", expires_at_unix_ms: String(Date.now() + 5 * 3600_000),
    items: [{ type_id: 34, quantity: 5, give: true }],
  }));
  await ok(call(page, m.csrf_token, "POST", "/api/v1/finance/sales", { type_id: 34, quantity: 10, unit_price: "100.00", fees: null, character_id: null, sold_at_unix_ms: null, category: "unclassified", note: "" }));

  for (const [path, heading] of [
    ["/app/", "Today"],
    ["/app/industry", "Industry"],
    ["/app/colonies", "Colonies"],
    ["/app/planning", "Planning"],
    ["/app/logistics/stock", "Stock"],
    ["/app/logistics/obligations", "Obligations"],
    ["/app/logistics/trips", "Trips"],
    ["/app/finance", "Finance"],
    ["/app/settings", "Settings"],
  ] as const) {
    await page.goto(path);
    await expect(page.getByRole("heading", { level: 1, name: heading })).toBeVisible();
    await expect(page.getByRole("heading", { level: 1, name: heading })).toBeFocused();
    await noHorizontalScroll(page);
    await expectNoAxeViolations(page);
  }
  // Keyboard: the skip link jumps to the main region.
  await page.goto("/app/");
  await page.getByRole("link", { name: "Skip to content" }).focus();
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/#main$/);
  await context.close();
});
