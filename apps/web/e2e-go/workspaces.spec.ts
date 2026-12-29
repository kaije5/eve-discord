import { expect, test } from "@playwright/test";
import { call, count, expectNoAxeViolations, newBrowser, noHorizontalScroll, pilotId, seed, signIn } from "./support";

test("a second workspace sees nothing of the first, and the first one's ids answer not found", async ({ browser, request }, info) => {
  const a = await newBrowser(browser, "full", info);
  const b = await newBrowser(browser, "full", info);
  const charA = pilotId(info, 11);
  const charB = pilotId(info, 12);
  const meA = await signIn(a.page, request, "full", charA, "Alpha Two");
  const meB = await signIn(b.page, request, "full", charB, "Bravo Two");
  expect(meA.workspace.id).not.toBe(meB.workspace.id);
  expect(meB.characters.map((c) => c.name)).toEqual(["Bravo Two"]);

  // A has an extractor, a manual stock row and a trip.
  await seed(request, "full", "colony", meA.workspace.id, charA);
  const manual = await call(a.page, meA.csrf_token, "POST", "/api/v1/stock/manual", { location_id: "60003760", type_id: 34, quantity: 500 });
  expect(manual.status, manual.text).toBe(200);
  const made = await call(a.page, meA.csrf_token, "POST", "/api/v1/trips", { name: "Alpha run", origin: "Jita", destination: "Home" });
  expect(made.status, made.text).toBe(200);
  const tripId = (JSON.parse(made.text) as { id: string }).id;
  const today = JSON.parse((await call(a.page, meA.csrf_token, "GET", "/api/v1/today")).text) as { items: { key: string }[] };
  const key = today.items[0]?.key ?? "";
  expect(key).toContain("colonies:extractor:");
  const stockA = JSON.parse((await call(a.page, meA.csrf_token, "GET", "/api/v1/stock")).text) as { manual: { id: string }[] };
  const rowId = stockA.manual[0]?.id ?? "";
  expect(rowId).toMatch(/^[0-9a-f]{32}$/);

  // B sees none of it, in the page and in the API.
  await b.page.goto("/app/");
  await expect(b.page.getByRole("heading", { level: 1, name: "Today" })).toBeVisible();
  await expect(b.page.getByText("An extractor")).toHaveCount(0);
  const todayB = JSON.parse((await call(b.page, meB.csrf_token, "GET", "/api/v1/today")).text) as { items: unknown[]; snoozed: unknown[] };
  expect(todayB.items).toEqual([]);
  expect(todayB.snoozed).toEqual([]);
  const tripsB = JSON.parse((await call(b.page, meB.csrf_token, "GET", "/api/v1/trips")).text) as { trips: unknown[] };
  expect(tripsB.trips).toEqual([]);
  const stockB = JSON.parse((await call(b.page, meB.csrf_token, "GET", "/api/v1/stock")).text) as { manual: unknown[]; lines: unknown[] };
  expect(stockB.manual).toEqual([]);

  // B guessing A's ids changes nothing and learns nothing: every answer is "not found".
  for (const [method, path, body] of [
    ["PUT", `/api/v1/today/snoozes/${encodeURIComponent(key)}`, undefined],
    ["GET", `/api/v1/trips/${tripId}`, undefined],
    ["POST", `/api/v1/trips/${tripId}/cancel`, { version: 1 }],
    ["POST", `/api/v1/trips/${tripId}/holds`, { version: 1, name: "x", capacity_m3: "100", accepted: null }],
    ["DELETE", `/api/v1/stock/manual/${rowId}?version=1`, undefined],
  ] as const) {
    const r = await call(b.page, meB.csrf_token, method, path, body);
    expect(r.status, `${method} ${path}: ${r.text}`).toBe(404);
  }
  expect(await count(request, "full", "today_snoozes", meB.workspace.id)).toBe(0);
  expect(await count(request, "full", "today_snoozes", meA.workspace.id)).toBe(0);
  expect(await count(request, "full", "inventory_manual_stock", meA.workspace.id)).toBe(1);

  // A still has everything.
  await a.page.goto("/app/logistics/trips");
  await expect(a.page.getByRole("button", { name: /Alpha run/ })).toBeVisible();
  await a.context.close();
  await b.context.close();
});

test("Today: snooze survives a reload, an unsnooze shows it again, changed evidence brings it back", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 21);
  const m = await signIn(page, request, "full", char, "Alpha Today");
  await seed(request, "full", "colony", m.workspace.id, char);

  await page.goto("/app/");
  const needsNow = page.getByRole("region", { name: "Needs you now" });
  await expect(needsNow.getByRole("link", { name: /extractor/i })).toHaveAttribute("href", "/app/colonies");
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);

  await page.getByRole("button", { name: /Snooze An extractor/ }).click();
  await expect(page.getByText("Snoozed (1)")).toBeVisible();
  expect(await count(request, "full", "today_snoozes", m.workspace.id)).toBe(1);
  await page.reload();
  await expect(page.getByText("Snoozed (1)")).toBeVisible();
  await expect(needsNow.getByRole("link", { name: /extractor/i })).toHaveCount(0);

  // Unsnooze: the same item is back, and the snooze row is gone.
  await page.getByText("Snoozed (1)").click();
  await page.getByRole("button", { name: /Unsnooze|Show again/ }).first().click();
  await expect(needsNow.getByRole("link", { name: /extractor/i })).toBeVisible();
  expect(await count(request, "full", "today_snoozes", m.workspace.id)).toBe(0);

  // Snooze again, then the next colonies sync shows the program ending sooner: the evidence
  // differs, so the item shows again and the stale snooze is pruned.
  await page.getByRole("button", { name: /Snooze An extractor/ }).click();
  await expect(page.getByText("Snoozed (1)")).toBeVisible();
  await seed(request, "full", "evidence-sooner", m.workspace.id, char);
  await page.reload();
  await expect(needsNow.getByRole("link", { name: /extractor/i })).toBeVisible();
  await expect(page.getByText("Snoozed (1)")).toHaveCount(0);
  expect(await count(request, "full", "today_snoozes", m.workspace.id)).toBe(0);

  // The extractor restarted a week out: the evidence is gone, so is the item.
  await seed(request, "full", "evidence-restarted", m.workspace.id, char);
  await page.reload();
  await expect(page.getByRole("heading", { level: 1, name: "Today" })).toBeVisible();
  await expect(needsNow.getByRole("link", { name: /extractor/i })).toHaveCount(0);
  await context.close();
});
