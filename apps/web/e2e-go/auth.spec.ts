import { expect, test } from "@playwright/test";
import { call, expectNoAxeViolations, FULL, newBrowser, noHorizontalScroll, OFF, pilotId, signIn } from "./support";

test("sign in with EVE, reach your own workspace, sign out, and the old session is refused", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  await page.goto("/app/");
  await expect(page.getByRole("heading", { level: 1, name: "Welcome to EVE Companion" })).toBeVisible();
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);

  const character = pilotId(info, 1);
  const m = await signIn(page, request, "full", character, "Alpha Pilot");
  expect(m.characters.map((c) => c.name)).toEqual(["Alpha Pilot"]);
  expect(m.workspace.id).toMatch(/^[0-9a-f]{32}$/);
  expect(m.csrf_token.length).toBeGreaterThan(20);

  const session = (await context.cookies()).find((c) => c.name === "eve_session");
  expect(session?.httpOnly).toBe(true);

  await page.goto("/app/settings");
  await page.getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Welcome to EVE Companion" })).toBeVisible();
  // The browser still holds the old cookie value; the server no longer accepts it.
  const old = await request.get(`${FULL}/api/v1/me`, { headers: { Cookie: `eve_session=${session?.value}` } });
  expect(old.status()).toBe(401);

  // A returning pilot signs in again and reaches the same workspace.
  const again = await signIn(page, request, "full", character, "Alpha Pilot");
  expect(again.workspace.id).toBe(m.workspace.id);
  await context.close();
});

test("a state-changing call needs the anti-forgery token", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  await signIn(page, request, "full", pilotId(info, 2), "Bravo Pilot");
  const noToken = await call(page, "", "PUT", "/api/v1/today/snoozes/colonies%3Aextractor%3A1");
  expect(noToken.status).toBe(403);
  await context.close();
});

test("with logistics, finance, industry, planning, contracts and colonies off, their pages say so and their routes are absent", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "off", info);
  const m = await signIn(page, request, "off", pilotId(info, 3), "Charlie Pilot");
  expect(m.modules.logistics).toBeFalsy();
  expect(m.modules.finance).toBeFalsy();
  expect(m.modules.industry).toBeFalsy();
  expect(m.modules.inventory).toBe(true);
  for (const [path, heading] of [
    ["/app/logistics/trips", "Trips"],
    ["/app/finance", "Finance"],
    ["/app/industry", "Industry"],
    ["/app/planning", "Planning"],
    ["/app/colonies", "Colonies"],
    ["/app/logistics/obligations", "Obligations"],
  ] as const) {
    await page.goto(`${OFF}${path}`);
    await expect(page.getByRole("heading", { level: 1, name: heading })).toBeVisible();
    await expect(page.getByRole("status").filter({ hasText: /(turned|switched) off (on this server|for this workspace)/ })).toBeVisible();
    await noHorizontalScroll(page);
  }
  for (const route of ["/api/v1/trips", "/api/v1/finance", "/api/v1/industry", "/api/v1/planning", "/api/v1/colonies", "/api/v1/obligations"]) {
    const r = await call(page, m.csrf_token, "GET", route);
    expect(r.status, route).toBe(404);
  }
  // Stock and Today stay: inventory and the Today page are on.
  await page.goto(`${OFF}/app/logistics/stock`);
  await expect(page.getByRole("heading", { level: 1, name: "Stock" })).toBeVisible();
  await expectNoAxeViolations(page);
  await context.close();
});
