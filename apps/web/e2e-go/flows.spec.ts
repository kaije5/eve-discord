import { expect, test } from "@playwright/test";
import { call, count, CONTROL, expectNoAxeViolations, followConsentOverLoopback, newBrowser, noHorizontalScroll, pilotId, seed, signIn } from "./support";

test("a permission is granted through EVE, feeds stock, and a revoked grant asks to reconnect without losing the page", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 31);
  const m = await signIn(page, request, "full", char, "Alpha Grant");
  await seed(request, "full", "esi-assets", m.workspace.id, char);

  await followConsentOverLoopback(page);
  await page.goto("/app/settings");
  for (const name of ["Account", "EVE access", "Notifications"]) {
    await expect(page.getByRole("heading", { level: 2, name })).toBeVisible();
  }
  // The consent leg: the page sends the pilot to EVE, EVE (controlled) returns the same character.
  await request.post(`${CONTROL}/control/next-login?world=full`, { data: { character: char, name: "Alpha Grant" } });
  await page.getByRole("button", { name: /^Connect assets for Alpha Grant/ }).click();
  // EVE returns the pilot to the application, which lands on Today; the grant is in Settings.
  await expect(page.getByRole("heading", { level: 1, name: "Today" })).toBeVisible();
  await page.goto("/app/settings");
  await expect(page.getByRole("button", { name: "Disconnect Alpha Grant" }).or(page.getByRole("button", { name: /^Disconnect/ })).first()).toBeVisible();
  await expect.poll(async () => count(request, "full", "grants_grants", m.workspace.id)).toBe(1);

  // The scheduled sync reads the controlled ESI and the stock page shows what it found.
  await page.goto("/app/logistics/stock");
  await expect.poll(async () => count(request, "full", "inventory_snapshots", m.workspace.id), { timeout: 30_000 }).toBeGreaterThan(0);
  await page.reload();
  await expect(page.getByRole("table", { name: "Stock by place and item" })).toContainText("Tritanium");

  // EVE stops accepting the stored permission.
  await seed(request, "full", "grant-reauth", m.workspace.id, char);
  await page.goto("/app/settings");
  await expect(page.getByText(/reconnect/i).first()).toBeVisible();
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);
  await page.goto("/app/");
  await expect(page.getByRole("region", { name: "Needs you now" }).getByRole("link", { name: /reconnect|permission/i })).toHaveAttribute("href", "/app/settings");
  // The rest of the workspace still works.
  const stock = await call(page, m.csrf_token, "GET", "/api/v1/stock");
  expect(stock.status).toBe(200);
  await context.close();
});

test("stock to trip to receipt: enter stock, plan a trip, reserve, collect, deliver, and the trip is complete", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 41);
  const m = await signIn(page, request, "full", char, "Alpha Haul");
  const failed: string[] = [];
  page.on("response", async (r) => {
    if (r.url().includes("/api/") && r.status() >= 400) failed.push(`${r.status()} ${r.request().method()} ${new URL(r.url()).pathname} ${await r.text().catch(() => "")}`);
  });

  // Stock the pilot reports by hand (the browser has no item search, so ids are typed).
  await page.goto("/app/logistics/stock");
  const add = page.getByRole("form", { name: "Add manual stock" });
  await add.getByLabel("Place id").fill("60003760");
  await add.getByLabel("Item type id").fill("34");
  await add.getByLabel("Quantity").fill("1000");
  await add.getByRole("button", { name: "Add manual stock" }).click();
  const table = page.getByRole("table", { name: "Stock by place and item" });
  await expect(table).toContainText("Tritanium");
  await expect(table).toContainText("1,000");
  await noHorizontalScroll(page);

  // A trip with one hold and one outbound line over that stock.
  await page.goto("/app/logistics/trips");
  const create = page.getByRole("form", { name: "New trip" });
  await create.getByLabel("Name").fill("Jita run");
  await create.getByLabel("From").fill("Jita");
  await create.getByLabel("To").fill("Home");
  await create.getByRole("button", { name: "Create trip" }).click();
  await expect(page.getByRole("heading", { name: /Jita run/ })).toBeVisible();
  const hold = page.getByRole("form", { name: "Add hold" });
  await hold.getByLabel("Hold name").fill("Cargo");
  await hold.getByLabel("Capacity (m³)").fill("100");
  await hold.getByRole("button", { name: "Add hold" }).click();
  await expect(page.getByText("Cargo").first()).toBeVisible();
  const line = page.getByRole("form", { name: "Add outbound line" });
  await line.getByLabel("Item type id").fill("34");
  await line.getByLabel("Quantity").fill("400");
  await line.getByLabel("Place id").fill("60003760");
  await line.getByRole("button", { name: "Add outbound line" }).click();
  await expect(page.getByRole("table", { name: "Outbound manifest" })).toContainText("Tritanium");

  // Reserve: the stock page now shows 400 held; collect: custody; deliver: complete.
  expect(await count(request, "full", "inventory_reservations", m.workspace.id)).toBe(0);
  await page.getByRole("button", { name: "Reserve stock for this trip" }).click();
  await expect(page.getByRole("button", { name: "Collect all of Tritanium" })).toBeVisible();
  expect(await count(request, "full", "inventory_reservations", m.workspace.id)).toBe(1);
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);
  await page.getByRole("button", { name: "Collect all of Tritanium" }).click();
  await expect(page.getByRole("button", { name: "Deliver Tritanium" })).toBeVisible();
  await page.getByLabel("Delivered total for Tritanium").fill("400");
  await page.getByRole("button", { name: "Deliver Tritanium" }).click();
  await expect(page.getByText("Complete", { exact: true }).first()).toBeVisible();
  const history = page.getByRole("table", { name: "Custody history" });
  await expect(history).toContainText("Web");
  await expect(history).toContainText("400");

  // The server agrees: the reservation was consumed, nothing is left held, and the trip says so.
  const trips = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/trips")).text) as { trips: { phase: string; name: string }[] };
  expect(trips.trips.map((t) => [t.name, t.phase])).toEqual([["Jita run", "reconciled"]]);
  // The pickup consumed the reservation; a consumed hold keeps counting against the stock until it
  // is counted again (the same as the Rust reference), so the figures stay 400 held and 600 free.
  const stock = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/stock")).text) as { lines: { source: string; type_id: number; reserved: number; available: number }[] };
  expect(stock.lines.filter((l) => l.source === "manual" && l.type_id === 34).map((l) => [l.reserved, l.available])).toEqual([[400, 600]]);

  // A repeated press changes nothing (the same step is idempotent on the totals).
  const lineId = (JSON.parse((await call(page, m.csrf_token, "GET", `/api/v1/trips`)).text) as { trips: { id: string }[] }).trips[0]?.id ?? "";
  const detail = JSON.parse((await call(page, m.csrf_token, "GET", `/api/v1/trips/${lineId}`)).text) as { lines: { id: string; delivered: number }[] };
  const again = await call(page, m.csrf_token, "POST", `/api/v1/trip-lines/${detail.lines[0]?.id}/deliver`, { expected: 0, target: 400 });
  expect([200, 409]).toContain(again.status);
  const after = JSON.parse((await call(page, m.csrf_token, "GET", `/api/v1/trips/${lineId}`)).text) as { lines: { delivered: number }[] };
  expect(after.lines[0]?.delivered).toBe(400);
  expect(failed).toEqual([]);
  await context.close();
});

test("one industry plan: stock is held, the job ends, and the delivery is recorded once", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 51);
  const m = await signIn(page, request, "full", char, "Alpha Maker");
  // Materials the pilot has: 20 units are needed for two runs (10 each).
  const stock = await call(page, m.csrf_token, "POST", "/api/v1/stock/manual", { location_id: "60003760", type_id: 34, quantity: 1000 });
  expect(stock.status, stock.text).toBe(200);
  await seed(request, "full", "industry-finished", m.workspace.id, char);

  // Today names the finished job and links to Industry.
  await page.goto("/app/");
  await expect(page.getByRole("region", { name: "Needs you now" }).getByRole("link", { name: "Hull run" })).toHaveAttribute("href", "/app/industry");
  await page.goto("/app/industry");
  const row = page.getByRole("listitem", { name: "Hull run" });
  await expect(row).toContainText("Finished");
  await expect(row).toContainText("Expected output 4");
  await noHorizontalScroll(page);
  await expectNoAxeViolations(page);

  await page.getByRole("button", { name: "Record delivery of Hull run" }).click();
  await expect(row).toContainText("delivered 4");
  await expect(page.getByRole("button", { name: "Record delivery of Hull run" })).toHaveCount(0);

  // The server: the plan is delivered with the planned output, the 20 units of materials stay
  // counted as used (a consumed hold), and a second delivery is refused and changes nothing.
  const plans = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/industry")).text) as { plans: { id: string; status: string; delivered_output: string | null }[] };
  expect(plans.plans.map((p) => [p.status, p.delivered_output])).toEqual([["delivered", "4"]]);
  const held = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/stock")).text) as { lines: { source: string; type_id: number; reserved: number }[] };
  expect(held.lines.filter((l) => l.source === "manual" && l.type_id === 34).map((l) => l.reserved)).toEqual([20]);
  const second = await call(page, m.csrf_token, "POST", `/api/v1/industry/plans/${plans.plans[0]?.id}/deliver`, { quantity: 4 });
  expect(second.status, second.text).toBe(409);
  const again = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/industry")).text) as { plans: { delivered_output: string | null }[] };
  expect(again.plans.map((p) => p.delivered_output)).toEqual(["4"]);
  await context.close();
});

test("unresolved finance: a sale with no known cost is shown apart and never as profit", async ({ browser, request }, info) => {
  const { context, page } = await newBrowser(browser, "full", info);
  const char = pilotId(info, 61);
  const m = await signIn(page, request, "full", char, "Alpha Trader");
  await page.goto("/app/finance");
  await expect(page.getByRole("heading", { level: 1, name: "Finance" })).toBeVisible();
  await expect(page.getByText("No unresolved sales.")).toBeVisible();

  // A sale of goods the workspace never bought: the cost basis is unknown.
  const sale = page.getByRole("form", { name: "Add a manual sale" });
  await sale.getByLabel("Item type id").fill("34");
  await sale.getByLabel("Quantity").fill("10");
  await sale.getByLabel("Unit price (ISK)").fill("100");
  await sale.getByRole("button", { name: /Add (manual )?sale/ }).click();
  const unresolved = page.getByRole("table", { name: "Unresolved sales" });
  await expect(unresolved).toBeVisible();
  await expect(unresolved).toContainText("1,000.00 ISK");
  await expect(unresolved).toContainText(/unknown|Unknown/);
  await noHorizontalScroll(page);

  const data = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/finance")).text) as { sales: { status: string; reason: string | null; profit: string | null; gross: string }[] };
  expect(data.sales).toHaveLength(1);
  expect(data.sales[0]?.status).toBe("unresolved");
  expect(data.sales[0]?.reason).toBe("basis_unknown");
  expect(data.sales[0]?.profit).toBeNull();
  expect(data.sales[0]?.gross).toBe("100000");

  // Buying the goods first makes the next sale of them realized, with a profit the page may show.
  const buy = page.getByRole("form", { name: "Add a manual purchase" });
  await buy.getByLabel("Item type id").fill("35");
  await buy.getByLabel("Quantity").fill("10");
  await buy.getByLabel("Unit cost (ISK), optional").fill("60");
  await buy.getByRole("button", { name: "Add purchase" }).click();
  await expect(page.getByRole("table", { name: "Purchases" })).toContainText("35");
  await sale.getByLabel("Item type id").fill("35");
  await sale.getByLabel("Quantity").fill("10");
  await sale.getByLabel("Unit price (ISK)").fill("100");
  await sale.getByRole("button", { name: /Add (manual )?sale/ }).click();
  // Known cost, but the fees are not confirmed yet: still unresolved, still not profit.
  await expect(unresolved).toContainText("Fees unreconciled");
  await expect(page.getByRole("table", { name: "Realized sales" })).toHaveCount(0);
  await unresolved.getByRole("button", { name: /enter fees for sale of type 35/i }).click();
  await unresolved.getByLabel(/fees \(isk\) for sale of type 35/i).fill("10");
  await unresolved.getByRole("button", { name: "Save fees" }).click();
  // 1,000.00 gross - 600.00 cost - 10.00 fees = 390.00 profit, now realized.
  await expect(page.getByRole("table", { name: "Realized sales" })).toContainText("390.00 ISK");
  const settled = JSON.parse((await call(page, m.csrf_token, "GET", "/api/v1/finance")).text) as { sales: { status: string; profit: string | null; type_id: number }[] };
  expect(settled.sales.filter((s) => s.type_id === 35).map((s) => [s.status, s.profit])).toEqual([["realized", "39000"]]);
  expect(settled.sales.filter((s) => s.type_id === 34).map((s) => [s.status, s.profit])).toEqual([["unresolved", null]]);
  await expectNoAxeViolations(page);
  await context.close();
});
